module github.com/fletchhq/tally/examples/saas

go 1.27

require (
	github.com/fletchhq/fletch/audit v0.2.1-0.20261205130124-ef193bd5a716
	github.com/fletchhq/fletch/auth v0.2.1-0.20261205130124-ef193bd5a716
	github.com/fletchhq/fletch/auth/rbac v0.2.1-0.20261205130124-ef193bd5a716
	github.com/fletchhq/fletch/nock v0.2.1-0.20261205130124-ef193bd5a716
	github.com/fletchhq/fletch/nock/sqlite v0.2.1-0.20261205130124-ef193bd5a716
	github.com/fletchhq/sight v0.0.0-20261205130500-4b2fa21bc27f
	github.com/fletchhq/tally v0.0.0
	github.com/fletchhq/tally/nock v0.0.0-00010101000000-000000000000
	github.com/fletchhq/tally/paddle v0.0.0-00010101000000-000000000000
	github.com/fletchhq/tally/portal v0.0.0-00010101000000-000000000000
	github.com/fletchhq/tally/sight v0.0.0-00010101000000-000000000000
	github.com/fletchhq/tally/stripe v0.0.0-00010101000000-000000000000
)

require (
	github.com/coder/websocket v1.8.15 // indirect
	github.com/dustin/go-humanize v1.1.0 // indirect
	github.com/fletchhq/fletch/alpine v0.2.1-0.20261205130124-ef193bd5a716 // indirect
	github.com/fletchhq/fletch/crest v0.2.1-0.20261205130124-ef193bd5a716 // indirect
	github.com/fletchhq/fletch/images v0.2.1-0.20261205130124-ef193bd5a716 // indirect
	github.com/fletchhq/fletch/live v0.2.1-0.20261205130124-ef193bd5a716 // indirect
	github.com/fletchhq/fletch/pubsub v0.2.1-0.20261205130124-ef193bd5a716 // indirect
	github.com/fletchhq/fletch/quiver v0.2.1-0.20261205130124-ef193bd5a716 // indirect
	github.com/fletchhq/fletch/router v0.2.1-0.20261205130124-ef193bd5a716 // indirect
	github.com/fletchhq/fletch/storage v0.2.1-0.20261205130124-ef193bd5a716 // indirect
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
	github.com/fletchhq/tally => ../..
	github.com/fletchhq/tally/nock => ../../nock
	github.com/fletchhq/tally/paddle => ../../paddle
	github.com/fletchhq/tally/portal => ../../portal
	github.com/fletchhq/tally/sight => ../../sight
	github.com/fletchhq/tally/stripe => ../../stripe
)
