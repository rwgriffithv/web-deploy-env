package derivatives

import "strings"

// DefaultAllowedMime is the built-in input allowlist. It includes common
// sniff aliases for audio containers; stored MIME is canonicalized below.
func DefaultAllowedMime(mime string) bool {
	switch mime {
	case "image/jpeg", "image/png", "image/webp", "image/avif",
		"application/pdf",
		"video/mp4", "video/webm", "video/quicktime",
		"audio/mpeg", "audio/ogg", "audio/wav", "audio/wave", "audio/x-wav",
		"audio/webm", "audio/mp4", "audio/x-m4a", "audio/m4a",
		"audio/flac", "audio/x-flac", "application/ogg",
		"text/plain":
		return true
	default:
		return false
	}
}

// BlockedInputMime is never allowed, even through MEDIA_ALLOWED_MIME. SVG can
// carry script and GIF is a legacy animation format outside the modern image
// policy.
func BlockedInputMime(mime string) bool {
	switch mime {
	case "image/svg+xml", "image/gif":
		return true
	default:
		return false
	}
}

// CanonicalMime normalizes sniff aliases to the stored MIME value.
func CanonicalMime(mime string) string {
	switch mime {
	case "audio/x-m4a", "audio/m4a":
		return "audio/mp4"
	case "audio/x-flac":
		return "audio/flac"
	case "audio/x-wav", "audio/wave":
		return "audio/wav"
	case "application/ogg", "audio/x-ogg":
		return "audio/ogg"
	case "image/jpg":
		return "image/jpeg"
	default:
		return mime
	}
}

// ExtensionForMime maps canonical and sniff MIME values to a storage
// extension. It returns "" for unsupported values.
func ExtensionForMime(mime string) string {
	switch CanonicalMime(mime) {
	case "image/jpeg":
		return "jpg"
	case "image/png":
		return "png"
	case "image/webp":
		return "webp"
	case "image/avif":
		return "avif"
	case "application/pdf":
		return "pdf"
	case "video/mp4":
		return "mp4"
	case "video/webm":
		return "webm"
	case "video/quicktime":
		return "mov"
	case "audio/mpeg":
		return "mp3"
	case "audio/ogg":
		return "ogg"
	case "audio/wav":
		return "wav"
	case "audio/webm":
		return "weba"
	case "audio/mp4":
		return "m4a"
	case "audio/flac":
		return "flac"
	case "text/plain":
		return "txt"
	default:
		return ""
	}
}

// AudioContainerMime normalizes an audio-only MP4/M4A or WebM container. It
// deliberately has no QuickTime entry: an audio-only .mov has no canonical web
// audio form and is rejected by ingest.
func AudioContainerMime(sniffed string) (mime, ext string, ok bool) {
	switch sniffed {
	case "video/mp4", "audio/mp4", "audio/x-m4a", "audio/m4a":
		return "audio/mp4", "m4a", true
	case "video/webm", "audio/webm":
		return "audio/webm", "weba", true
	default:
		return "", "", false
	}
}

// IsMediaContainer reports whether a sniffed type needs a stream probe to
// resolve video vs audio (and to reject audio-only QuickTime).
func IsMediaContainer(mime string) bool {
	switch mime {
	case "video/mp4", "video/webm", "video/quicktime",
		"audio/mp4", "audio/x-m4a", "audio/m4a", "audio/webm",
		"audio/mpeg", "audio/ogg", "audio/x-ogg", "application/ogg",
		"audio/wav", "audio/wave", "audio/x-wav",
		"audio/flac", "audio/x-flac":
		return true
	default:
		return false
	}
}

// CodecMatches reports whether an ffprobe codec name matches the expected
// logical codec for an output.
func CodecMatches(expected, actual string) bool {
	actual = strings.ToLower(strings.TrimSpace(actual))
	switch expected {
	case "h264":
		return actual == "h264"
	case "av1":
		return actual == "av1" || actual == "libsvtav1" || actual == "libaom-av1"
	case "aac":
		return actual == "aac"
	case "opus":
		return actual == "opus"
	default:
		return false
	}
}
