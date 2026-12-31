module github.com/rwgriffithv/web-deploy-env/services/media-server

go 1.27.5

require (
	github.com/davidbyttow/govips/v2 v2.20.0
	github.com/gabriel-vasile/mimetype v1.4.17
	github.com/jackc/pgx/v5 v5.7.6
	github.com/rwgriffithv/web-deploy-env/services/go-authkit v0.0.0
	github.com/tus/tusd/v2 v2.10.4
	golang.org/x/image v0.49.0
	golang.org/x/text v0.45.0
)

require (
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.2 // indirect
	golang.org/x/crypto v0.60.0 // indirect
	golang.org/x/exp v0.0.0-20260813180055-c1d0aacb2297 // indirect
	golang.org/x/net v0.64.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
)

replace github.com/rwgriffithv/web-deploy-env/services/go-authkit => ../go-authkit
