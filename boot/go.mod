module github.com/gblgo/gbl/boot

go 1.27

require (
	github.com/gblgo/gbl v0.0.0
	go.yaml.in/yaml/v3 v3.0.5
)

// Use the matching core checkout until the lifecycle protocol is released.
replace github.com/gblgo/gbl => ..
