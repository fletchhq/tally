module fletch.page/tally/examples/saas

go 1.27

require (
	fletch.page/audit v0.5.0
	fletch.page/auth v0.5.0
	fletch.page/auth/rbac v0.5.0
	fletch.page/nock v0.5.0
	fletch.page/nock/sqlite v0.5.0
	fletch.page/sight v0.4.0
	fletch.page/tally v0.2.0
	fletch.page/tally/nock v0.2.0
	fletch.page/tally/paddle v0.2.0
	fletch.page/tally/portal v0.2.0
	fletch.page/tally/sight v0.2.0
	fletch.page/tally/stripe v0.2.0
)

require (
	fletch.page/alpine v0.5.0 // indirect
	fletch.page/crest v0.5.0 // indirect
	fletch.page/images v0.5.0 // indirect
	fletch.page/live v0.5.0 // indirect
	fletch.page/pubsub v0.5.0 // indirect
	fletch.page/quiver v0.5.0 // indirect
	fletch.page/router v0.5.0 // indirect
	fletch.page/storage v0.5.0 // indirect
	github.com/coder/websocket v1.8.15 // indirect
	github.com/dustin/go-humanize v1.1.0 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/ncruces/go-strftime v1.1.0 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	golang.org/x/crypto v0.59.0 // indirect
	golang.org/x/image v0.48.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
	modernc.org/libc v1.80.1 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.12.1 // indirect
	modernc.org/sqlite v1.64.0 // indirect
)

replace (
	fletch.page/tally => ../..
	fletch.page/tally/nock => ../../nock
	fletch.page/tally/paddle => ../../paddle
	fletch.page/tally/portal => ../../portal
	fletch.page/tally/sight => ../../sight
	fletch.page/tally/stripe => ../../stripe
)
