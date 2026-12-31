module github.com/rwgriffithv/web-deploy-env/services/media-server

go 1.27.5

require (
	github.com/davidbyttow/govips/v2 v2.20.0
	github.com/gabriel-vasile/mimetype v1.4.17
	github.com/rwgriffithv/web-deploy-env/services/go-authkit v0.0.0
	github.com/tus/tusd/v2 v2.10.4
	golang.org/x/image v0.49.0
	golang.org/x/text v0.45.0
	modernc.org/sqlite v1.64.0
)

require (
	github.com/dustin/go-humanize v1.1.0 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/ncruces/go-strftime v1.1.0 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	golang.org/x/exp v0.0.0-20260813180055-c1d0aacb2297 // indirect
	golang.org/x/net v0.64.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
	modernc.org/libc v1.80.1 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.12.1 // indirect
)

replace github.com/rwgriffithv/web-deploy-env/services/go-authkit => ../go-authkit
