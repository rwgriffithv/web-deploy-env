//go:build cgo

package variants

/*
#cgo pkg-config: vips
#include <vips/vips.h>

static int encode_avif_file(const char *input, const char *output, int quality) {
	VipsImage *image = vips_image_new_from_file(input, NULL);
	if (image == NULL) {
		return -1;
	}
	// AVIF is HEIF with AV1 compression. govips' HEIF exporter always writes
	// HEVC, so this bridge owns the AV1 encode parameters.
	int result = vips_heifsave(image,
		output,
		"Q", quality,
		"compression", VIPS_FOREIGN_HEIF_COMPRESSION_AV1,
		NULL);
	g_object_unref(image);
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

	C.vips_error_clear()
	if code := C.encode_avif_file(cInput, cOutput, C.int(quality)); code != 0 {
		detail := strings.TrimSpace(C.GoString(C.vips_error_buffer()))
		C.vips_error_clear()
		if detail == "" {
			return fmt.Errorf("libvips heifsave failed with code %d", int(code))
		}
		return fmt.Errorf("libvips heifsave failed: %s", detail)
	}
	C.vips_error_clear()
	return nil
}
