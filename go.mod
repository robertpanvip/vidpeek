module github.com/robertpanvip/vidpeek

go 1.27

toolchain go1.27.4

replace github.com/robertpanvip/gox-core => ../gox-core

replace github.com/gox-projects/gox-backend/rust/go => ../gox-backend/rust/go

require (
	github.com/gox-projects/gox-backend/rust/go v0.0.0-00010101000000-000000000000
	github.com/robertpanvip/gox-core v0.0.0
)
