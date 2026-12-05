module github.com/fletchhq/tally/portal

go 1.27

require (
	github.com/fletchhq/fletch/alpine v0.2.1-0.20261205130124-ef193bd5a716
	github.com/fletchhq/fletch/auth v0.2.1-0.20261205130124-ef193bd5a716
	github.com/fletchhq/fletch/crest v0.2.1-0.20261205130124-ef193bd5a716
	github.com/fletchhq/fletch/router v0.2.1-0.20261205130124-ef193bd5a716
	github.com/fletchhq/tally v0.0.0-00010101000000-000000000000
)

require (
	golang.org/x/crypto v0.59.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
)

replace github.com/fletchhq/tally => ..
