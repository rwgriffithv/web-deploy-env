module github.com/rwgriffithv/web-deploy-env/services/speech-server

go 1.27.5

require (
	github.com/coder/websocket v1.8.17
	github.com/csukuangfj/piper-phonemize-go-linux v1.5.2
	github.com/jackc/pgx/v5 v5.7.6
	github.com/k2-fsa/sherpa-onnx-go/v2 v2.0.4
	github.com/rwgriffithv/web-deploy-env/services/go-authkit v0.0.0
	gopkg.in/hraban/opus.v2 v2.0.0-20230925203106-0188a62cb302
)

require (
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.2 // indirect
	github.com/k2-fsa/sherpa-onnx-go-linux/v2 v2.0.4 // indirect
	github.com/k2-fsa/sherpa-onnx-go-macos/v2 v2.0.4 // indirect
	github.com/k2-fsa/sherpa-onnx-go-windows/v2 v2.0.4 // indirect
	golang.org/x/crypto v0.37.0 // indirect
	golang.org/x/sync v0.24.0 // indirect
	golang.org/x/text v0.24.0 // indirect
)

replace github.com/rwgriffithv/web-deploy-env/services/go-authkit => ../go-authkit
