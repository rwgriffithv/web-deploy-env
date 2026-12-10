// Package serve streams stored media with range and conditional-request
// support, plus the security headers every media response carries.
package serve

import (
	"fmt"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

type Options struct {
	Private      bool
	DownloadName string
	Sandbox      bool
	ContentType  string
}

// contentTypeForExt maps stored extensions to their serving type. GIF is
// intentionally absent: the media service rejects it as a legacy format (see
// docs/media-server.md, "Security model").
func contentTypeForExt(ext string) string {
	switch ext {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".webp":
		return "image/webp"
	case ".avif":
		return "image/avif"
	case ".pdf":
		return "application/pdf"
	case ".mp4":
		return "video/mp4"
	case ".webm":
		return "video/webm"
	case ".mov":
		return "video/quicktime"
	case ".mp3":
		return "audio/mpeg"
	case ".ogg":
		return "audio/ogg"
	case ".wav":
		return "audio/wav"
	case ".weba":
		return "audio/webm"
	case ".txt":
		return "text/plain; charset=utf-8"
	default:
		return ""
	}
}

func contentType(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	if value := contentTypeForExt(ext); value != "" {
		return value
	}
	if value := mime.TypeByExtension(ext); value != "" {
		return value
	}
	return "application/octet-stream"
}

// encodeURIComponent matches the JavaScript function used by the TypeScript
// Content-Disposition builder.
func encodeURIComponent(value string) string {
	const unreserved = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_.!~*'()"
	var out strings.Builder
	for i := 0; i < len(value); i++ {
		b := value[i]
		if strings.IndexByte(unreserved, b) >= 0 {
			out.WriteByte(b)
			continue
		}
		fmt.Fprintf(&out, "%%%02X", b)
	}
	return out.String()
}

func attachmentHeader(name string) string {
	var fallback strings.Builder
	for _, r := range name {
		if r < 0x20 || r > 0x7e || r == '"' || r == '\\' {
			fallback.WriteByte('_')
			continue
		}
		fallback.WriteRune(r)
	}
	return fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`, fallback.String(), encodeURIComponent(name))
}

// ServeStoredFile writes the file at baseDir/relativePath. It returns only
// before any bytes are sent; once streaming starts, errors are handled by the
// http package.
func ServeStoredFile(w http.ResponseWriter, r *http.Request, baseDir, relativePath string, options Options) {
	cleanBase := filepath.Clean(baseDir)
	fullPath := filepath.Join(cleanBase, relativePath)
	if !strings.HasPrefix(fullPath, cleanBase+string(os.PathSeparator)) {
		http.NotFound(w, r)
		return
	}
	file, err := os.Open(fullPath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}

	header := w.Header()
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Cross-Origin-Resource-Policy", "same-site")
	if options.Private {
		header.Set("Cache-Control", "private, no-store")
		header.Set("Referrer-Policy", "no-referrer")
	} else {
		header.Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	if options.DownloadName != "" {
		header.Set("Content-Disposition", attachmentHeader(options.DownloadName))
	}
	if options.Sandbox {
		header.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	}
	if options.ContentType != "" {
		header.Set("Content-Type", options.ContentType)
	} else {
		header.Set("Content-Type", contentType(fullPath))
	}
	// Strong validator: http.ServeContent only honours If-Range for strong
	// ETags, so a weak W/"…" value would make browsers re-download the whole
	// file on every seek/resume. Stored media is immutable, and size+mtime is
	// sufficient to distinguish revisions.
	header.Set("ETag", fmt.Sprintf(`"%x-%x"`, info.Size(), info.ModTime().UnixMilli()))
	// send() advertises range support on every response, including 304s,
	// which http.ServeContent does not do.
	header.Set("Accept-Ranges", "bytes")

	http.ServeContent(w, r, info.Name(), info.ModTime(), file)
}
