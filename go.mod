module github.com/robertpanvip/vidpeek

go 1.27

toolchain go1.27.4

replace github.com/robertpanvip/gox-core => ../gox-core

replace github.com/gox-projects/gox-backend/rust/go => ../gox-backend/rust/go

require (
	github.com/go-rod/rod v0.116.2
	github.com/gox-projects/gox-backend/rust/go v0.0.0-00010101000000-000000000000
	github.com/jchv/go-webview2 v0.0.0-20260205173254-56598839c808
	github.com/robertpanvip/gox-core v0.0.0
	golang.org/x/sys v0.26.0
)

require (
	github.com/jchv/go-winloader v0.0.0-20250406163304-c1995be93bd1 // indirect
	github.com/ysmood/fetchup v0.2.3 // indirect
	github.com/ysmood/goob v0.4.0 // indirect
	github.com/ysmood/got v0.40.0 // indirect
	github.com/ysmood/gson v0.7.3 // indirect
	github.com/ysmood/leakless v0.9.0 // indirect
)
