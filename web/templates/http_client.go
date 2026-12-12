package templates

import _ "embed"

// HTTPClientJS also supports standalone composer fragments without the base layout.
//
//go:embed http_client.js
var HTTPClientJS string
