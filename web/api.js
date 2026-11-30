// The dashboard was written against TinyObs's V1 endpoints. v1Fetch answers
// those same URLs by calling the Prometheus HTTP API instead, and returns the
// V1 response shapes, so the server only has to serve one API.
(function () {
    const json = (status, body) => ({
        ok: status < 400,
        status,
        statusText: status < 400 ? 'OK' : 'Error',
        json: async () => body,
        text: async () => (typeof body === 'string' ? body : JSON.stringify(body)),
    });

    async function prom(path, params) {
        const res = await fetch('/api/v1/' + path + '?' + new URLSearchParams(params));
        const body = await res.json();
        if (body.status !== 'success') throw Object.assign(new Error(body.error || res.statusText), { status: res.status });
        return body.data;
    }

    // Counters are charted as their per-second rate: a cumulative total only
    // ever climbs and hides what is happening now.
    const isCounter = (name) => /(_total|_count|_sum|_bucket)$/.test(name);
    window.isCounter = isCounter;

    const withoutName = (m) => { const l = { ...m }; delete l.__name__; return l; };
    const seconds = (iso, fallback) => (iso ? Date.parse(iso) : fallback) / 1000;

    // Metadata is keyed by metric family: http_request_duration_seconds,
    // not its _bucket, _sum and _count series.
    function typeOf(meta, name) {
        if (meta[name]) return meta[name][0]?.type;
        const family = name.replace(/_(bucket|sum|count)$/, '');
        const t = meta[family]?.[0]?.type;
        return t === 'histogram' || t === 'summary' ? t : undefined;
    }

    const labelKey = (m) => JSON.stringify(Object.entries(m).sort());

    // Every series with data in [start, end], from /api/v1/series, which
    // answers from the in-memory index without reading a sample. The
    // dashboard polls this every 15s; loading samples here instead (as
    // last_over_time over the range did) cost ~1s at 10k series and exceeded
    // the query sample limit beyond ~20k.
    //
    // With values=1 (Explore), each series also gets its current value from
    // an instant query, which reads only the 5-minute lookback window.
    async function latest(q) {
        const end = seconds(q.get('end'), Date.now());
        const start = seconds(q.get('start'), Date.now() - 3600e3);
        const all = '{__name__=~".+"}';
        const [series, meta, current] = await Promise.all([
            prom('series', { 'match[]': all, start, end }),
            prom('metadata', {}).catch(() => ({})),
            q.get('values') ? prom('query', { query: all, time: end }) : null,
        ]);
        const values = new Map((current?.result || []).map((s) => [labelKey(s.metric), parseFloat(s.value[1])]));
        const metrics = series.map((m) => ({
            name: m.__name__,
            type: typeOf(meta, m.__name__),
            value: values.get(labelKey(m)),
            labels: withoutName(m),
            timestamp: new Date(end * 1000).toISOString(),
        }));
        return { metrics, count: metrics.length };
    }

    // The quantiles a histogram family is charted as, and the PromQL for one
    // of them: per service, across every other label, from the buckets' rate.
    const QUANTILES = [0.5, 0.9, 0.99];
    window.quantileQuery = (family, q, window = '5m', endpoint) => {
        const sel = (extra) => `{__name__=${JSON.stringify(family + '_bucket')}${extra}}`;
        const rate = endpoint
            ? `rate(${sel(`, path=${JSON.stringify(endpoint)}`)}[${window}]) or rate(${sel(`, endpoint=${JSON.stringify(endpoint)}`)}[${window}])`
            : `rate(${sel('')}[${window}])`;
        return `histogram_quantile(${q}, sum by (le, service, job) (${rate}))`;
    };

    // A histogram family over [start, end] as p50/p90/p99 lines. Raw bucket
    // rates are what is stored, but nobody reads latency that way.
    async function quantiles(family, start, end, step, endpoint) {
        const window = `${Math.max(300, 4 * step)}s`;
        const results = await Promise.all(QUANTILES.map((q) =>
            prom('query_range', { query: quantileQuery(family, q, window, endpoint), start, end, step })));
        return results.flatMap((data, i) => data.result.map((s) => ({
            metric: family,
            labels: { ...s.metric, quantile: 'p' + QUANTILES[i] * 100 },
            points: s.values.map(([t, v]) => ({ t: Math.round(t * 1000), v: parseFloat(v) }))
                .filter((p) => !Number.isNaN(p.v)),
        })));
    }

    // One metric's series over [start, end], at most maxPoints per series.
    async function range(q) {
        const name = q.get('metric');
        const end = seconds(q.get('end'), Date.now());
        const start = seconds(q.get('start'), Date.now() - 3600e3);
        const maxPoints = parseInt(q.get('maxPoints') || '1000', 10);
        const step = Math.max(15, Math.ceil((end - start) / maxPoints));
        if (q.get('histogram')) {
            return { metric: name, data: await quantiles(name, start, end, step, q.get('endpoint')) };
        }
        const selector = `{__name__=${JSON.stringify(name)}}`;
        const query = isCounter(name) ? `rate(${selector}[${Math.max(300, 4 * step)}s])` : selector;
        const data = await prom('query_range', { query, start, end, step });
        return {
            data: data.result.map((s) => ({
                metric: name,
                labels: withoutName(s.metric),
                points: s.values.map(([t, v]) => ({ t: Math.round(t * 1000), v: parseFloat(v) })),
            })),
        };
    }

    // A PromQL range query over the last hour.
    async function execute(body) {
        const { query } = JSON.parse(body);
        const end = Date.now() / 1000;
        const data = await prom('query_range', { query, start: end - 3600, end, step: 15 });
        return { status: 'success', query, data };
    }

    // Server totals, read from TinyObs's own /metrics.
    async function metricsText() {
        const text = await (await fetch('/metrics')).text();
        const get = (name) => {
            const m = text.match(new RegExp('^' + name + ' (\\S+)$', 'm'));
            return m ? parseFloat(m[1]) : 0;
        };
        return get;
    }

    async function stats() {
        const get = await metricsText();
        return { TotalMetrics: get('tinyobs_samples_appended_total'), TotalSeries: get('tinyobs_series') };
    }

    // Disk is bounded by series limit and retention rather than a byte cap;
    // report that bound so the usage gauge stays meaningful.
    async function storage() {
        const get = await metricsText();
        const bound = get('tinyobs_series_limit') * (get('tinyobs_retention_seconds') / 15) * 14;
        return { used_bytes: get('tinyobs_storage_bytes'), max_bytes: bound };
    }

    window.v1Fetch = async function (url, opts) {
        const u = new URL(url, location.origin);
        try {
            switch (u.pathname) {
                case '/v1/query': return json(200, await latest(u.searchParams));
                case '/v1/query/range': return json(200, await range(u.searchParams));
                case '/v1/query/execute': return json(200, await execute(opts.body));
                case '/v1/stats': return json(200, await stats());
                case '/v1/storage': return json(200, await storage());
            }
            return json(404, { error: 'unknown endpoint ' + u.pathname });
        } catch (err) {
            return json(err.status || 500, err.message);
        }
    };
})();
