package web

import (
	"dixie/internal/asr"
	"dixie/internal/localmodels"
)

// localDeviceHTML says where the app's own models run (GPU or CPU, and why), for System > Models.
// localmodels.DeviceStatus and asr.Device probe the GPU build once per process (a second or two the first time).
func localDeviceHTML() string {
	return `<p class="note" id="local-device"><b>Local models</b> (embeddings, reranking): ` + H(localmodels.DeviceStatus()) +
		`<br><b>Speech to text</b>: ` + H(asr.Device()) + `</p>`
}
