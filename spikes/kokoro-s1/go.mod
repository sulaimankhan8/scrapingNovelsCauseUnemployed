module novelarchiver/spikes/kokoro-s1

go 1.27.2

require (
	github.com/k2-fsa/sherpa-onnx-go-windows/v2 v2.0.3
	golang.org/x/sys v0.50.0
	novelarchiver v0.0.0
)

require (
	golang.org/x/net v0.63.0 // indirect
	golang.org/x/text v0.44.0 // indirect
)

replace novelarchiver => ../..
