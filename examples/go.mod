module github.com/kombifyio/SpeechKit/examples

go 1.27.3

replace github.com/kombifyio/SpeechKit => ..

require (
	github.com/kombifyio/SpeechKit v0.77.7
	github.com/kombifyio/SpeechKit/pkg/speechkit/x v0.0.0
)

require (
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/cilium/ebpf v0.22.0 // indirect
	github.com/coder/websocket v1.8.16 // indirect
	github.com/gen2brain/malgo v0.11.28 // indirect
	github.com/go-logr/logr v1.4.4 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	github.com/hajimehoshi/go-mp3 v0.3.4 // indirect
	go.opentelemetry.io/auto/sdk v1.2.2 // indirect
	go.opentelemetry.io/otel v1.48.0 // indirect
	go.opentelemetry.io/otel/log v1.48.0 // indirect
	go.opentelemetry.io/otel/metric v1.48.0 // indirect
	go.opentelemetry.io/otel/trace v1.48.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
	golang.org/x/text v0.44.0 // indirect
)

replace github.com/kombifyio/SpeechKit/pkg/speechkit/x => ../pkg/speechkit/x
