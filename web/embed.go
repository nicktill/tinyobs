// Package web holds the dashboard, compiled into the server binary so that
// TinyObs runs from any directory, and offline: Chart.js is vendored rather
// than loaded from a CDN.
package web

import "embed"

// FS holds the dashboard's files, served under /web/.
//
//go:embed dashboard.html dashboard.css dashboard.js api.js favicon.svg fonts vendor
var FS embed.FS
