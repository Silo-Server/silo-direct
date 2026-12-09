module github.com/Silo-Server/silo-direct

go 1.27.4

require (
	github.com/darthShadow/shunpike v0.2.0
	golang.org/x/mobile v0.0.0-20261202152028-1141fba19917
)

require (
	golang.org/x/mod v0.43.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/tools v0.53.0 // indirect
)

// A dependency's replace lines do not apply to its consumers, so these two copy shunpike v0.2.0's go.mod.
replace github.com/quic-go/quic-go => github.com/darthShadow/quic-go v0.66.0-shunpike.1

replace tailscale.com => github.com/darthShadow/tailscale v1.106.1-shunpike.1

tool (
	golang.org/x/mobile/cmd/gobind
	golang.org/x/mobile/cmd/gomobile
)
