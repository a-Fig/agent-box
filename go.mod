module github.com/a-Fig/agent-box

go 1.27.5

require (
	github.com/coder/websocket v1.8.17
	github.com/crgimenes/glaze v0.0.83
	golang.org/x/sys v0.45.0
)

require github.com/ebitengine/purego v0.11.3 // indirect

// FIPS mode is off, as it is by default: a release is built with GOFIPS140=v1.0.0 only for a
// crypto module without the 32 MB buffer (docs/releasing.md).
godebug fips140=off
