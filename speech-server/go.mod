module github.com/rwgriffithv/web-deploy-env/speech-server

go 1.27.5

require (
	github.com/coder/websocket v1.8.16
	github.com/csukuangfj/piper-phonemize-go-linux v1.5.2
	github.com/k2-fsa/sherpa-onnx-go/v2 v2.0.4
	github.com/rwgriffithv/web-deploy-env/go-authkit v0.0.0
	github.com/tggo/goSentencePiece v1.1.0
	gopkg.in/hraban/opus.v2 v2.0.0-20230925203106-0188a62cb302
	modernc.org/sqlite v1.64.0
)

require (
	github.com/dustin/go-humanize v1.1.0 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/k2-fsa/sherpa-onnx-go-linux/v2 v2.0.4 // indirect
	github.com/k2-fsa/sherpa-onnx-go-macos/v2 v2.0.4 // indirect
	github.com/k2-fsa/sherpa-onnx-go-windows/v2 v2.0.4 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/ncruces/go-strftime v1.1.0 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	golang.org/x/sys v0.49.0 // indirect
	google.golang.org/protobuf v1.36.11 // indirect
	modernc.org/libc v1.80.1 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.12.1 // indirect
)

replace github.com/rwgriffithv/web-deploy-env/go-authkit => ../go-authkit
