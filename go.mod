// The root holds no Go code: each provider is a module of its own under its
// directory, joined by go.work so the root targets cover them all. The root
// pins the tools the providers' targets run.
module github.com/giantswarm/substrate-credential-providers

go 1.27.2

require (
	golang.org/x/mod v0.44.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
	golang.org/x/telemetry v0.0.0-20261209163622-71384a4e5764 // indirect
	golang.org/x/tools v0.54.0 // indirect
	golang.org/x/vuln v1.11.0 // indirect
)

tool golang.org/x/vuln/cmd/govulncheck
