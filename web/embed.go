// Package web is the dashboard: the page, its styles and its ES modules,
// compiled into the binary so that a built bridge serves them without the
// checkout. It holds no Go code besides the embedded files.
package web

import "embed"

// FS is the page's files, as the dashboard serves them under /, and the
// Fridolin app's under /app/ (docs/APP.md). Only the pages are embedded: this folder also holds its JavaScript tests, the
// package.json node reads for them, and the tsconfig.json and types/
// declarations TypeScript's checker reads (make typecheck-web).
//
//go:embed index.html favicon.svg assets app
var FS embed.FS
