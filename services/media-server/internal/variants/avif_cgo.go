//go:build cgo

package variants

/*
#cgo pkg-config: vips
#include <stddef.h>
#include <stdio.h>
#include <vips/vips.h>

static int encode_avif_file(const char *input, const char *output, int quality,
		char *detail, size_t detail_len) {
	if (detail != NULL && detail_len > 0) {
		detail[0] = '\0';
	}
	vips_error_clear();
	int result = 0;
	VipsImage *image = vips_image_new_from_file(input, NULL);
	if (image == NULL) {
		result = -1;
	} else {
		// AVIF is HEIF with AV1 compression. govips' HEIF exporter always
		// writes HEVC, so this bridge owns the AV1 encode parameters.
		result = vips_heifsave(image,
			output,
			"Q", quality,
			"compression", VIPS_FOREIGN_HEIF_COMPRESSION_AV1,
			NULL);
		g_object_unref(image);
	}
	if (result != 0) {
		const char *message = vips_error_buffer();
		if (detail != NULL && detail_len > 0 && message != NULL) {
			snprintf(detail, detail_len, "%s", message);
		}
		vips_error_clear();
	}
	return result;
}
*/
import "C"

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"
)

// encodeAVIFBuffer writes PNG bytes to a temp file and re-encodes them as
// AVIF through libvips. A file path is needed because libvips' heifsave is a
// save-to-target operation.
func encodeAVIFBuffer(png []byte, outputPath string, quality int) error {
	temp, err := os.CreateTemp(filepath.Dir(outputPath), "avif-*.png")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	defer func() { _ = os.Remove(tempPath) }()
	if _, err := temp.Write(png); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}

	cInput := C.CString(tempPath)
	defer C.free(unsafe.Pointer(cInput))
	cOutput := C.CString(outputPath)
	defer C.free(unsafe.Pointer(cOutput))

	// libvips keeps its error buffer per thread, so the C bridge captures the
	// detail during the same call that invokes vips_heifsave.
	detailBuffer := make([]byte, 1024)
	detail := (*C.char)(unsafe.Pointer(&detailBuffer[0]))
	if code := C.encode_avif_file(cInput, cOutput, C.int(quality), detail, C.size_t(len(detailBuffer))); code != 0 {
		message := strings.TrimSpace(C.GoString(detail))
		if message == "" {
			return fmt.Errorf("libvips heifsave failed with code %d", int(code))
		}
		return fmt.Errorf("libvips heifsave failed: %s", message)
	}
	return nil
}
