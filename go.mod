module github.com/robertpanvip/vidpeek

go 1.27

toolchain go1.27.4

replace github.com/robertpanvip/gox-core => ../gox-core

replace github.com/gox-projects/gox-backend/rust/go => ../gox-backend/rust/go

require (
	github.com/chromedp/cdproto v0.0.0-20241003230502-a4a8f7c660df
	github.com/chromedp/chromedp v0.11.0
	github.com/gox-projects/gox-backend/rust/go v0.0.0-00010101000000-000000000000
	github.com/robertpanvip/gox-core v0.0.0
)

require (
	github.com/chromedp/sysutil v1.0.0 // indirect
	github.com/go-json-experiment/json v0.0.0-20260213210345-44df1a37e875 // indirect
	github.com/gobwas/httphead v0.1.0 // indirect
	github.com/gobwas/pool v0.2.1 // indirect
	github.com/gobwas/ws v1.4.0 // indirect
	github.com/josharian/intern v1.0.0 // indirect
	github.com/mailru/easyjson v0.7.7 // indirect
	golang.org/x/sys v0.26.0 // indirect
)
