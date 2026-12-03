//go:build t3extras

package extras

import _ "embed"

//go:embed loader.bundle.mjs
var WorkflowLoader string

//go:embed renderer.js
var PreviewRenderer string
