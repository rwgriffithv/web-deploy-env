package store

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	ModerationEventWarningIssued   = "warning_issued"
	ModerationEventWarningRevoked  = "warning_revoked"
	ModerationEventBanIssued       = "ban_issued"
	ModerationEventBanLifted       = "ban_lifted"
	ModerationEventLexiconReplaced = "lexicon_replaced"

	ServiceModerationActor = "service:api"

	MaxWarningReasonBytes    = 256
	MaxBanDurationSeconds    = 315360000
	MaxAdminWarningList      = 100
	MaxActiveWarningList     = 100
	MaxModerationEventPage   = 100
	DefaultDirectoryPageSize = 20
	MaxDirectoryPageSize     = 100
	MaxDirectoryOffset       = 1000000
	MaxDirectoryMinWarnings  = 1000000
)

// ModerationLexicon is the stored block-term list current shape plus its CAS
// revision.
type ModerationLexicon struct {
	Revision  int      `json:"revision"`
	UpdatedAt int64    `json:"updatedAt"`
	UpdatedBy string   `json:"-"`
	Terms     []string `json:"terms"`
}

type ModerationWarning struct {
	ID             string
	AuthSub        string
	Reason         string
	IssuedBy       string
	CreatedAt      int64
	AcknowledgedAt *int64
	RevokedAt      *int64
	RevokedBy      *string
}

type ModerationBan struct {
	AuthSub     string
	BannedUntil int64
	Reason      *string
	IssuedBy    string
	IssuedAt    int64
	UpdatedAt   int64
}

type ModerationEvent struct {
	Seq       int64
	Kind      string
	AuthSub   *string
	Actor     string
	Detail    *string
	CreatedAt int64
}

type ModerationWarningSummary struct {
	Active       int `json:"active"`
	Acknowledged int `json:"acknowledged"`
	Revoked      int `json:"revoked"`
	Total        int `json:"total"`
}

type ModerationUserSummary struct {
	AuthSub                string
	ActiveBan              *ModerationBan
	UnacknowledgedWarnings int
	TotalWarnings          int
}

type ModerationUserDetail struct {
	AuthSub        string
	ActiveBan      *ModerationBan
	Warnings       []ModerationWarning
	WarningSummary ModerationWarningSummary
}

type ModerationDirectoryQuery struct {
	// AuthSubs filters the directory to the listed auth subjects. A nil slice
	// applies no auth-sub filter; a non-nil empty slice matches no users.
	AuthSubs      []string
	Limit         int
	Offset        int
	BanStatus     string
	WarningStatus string
	MinWarnings   int
	Sort          string
	Direction     string
}

type ModerationDirectoryUser struct {
	AuthSub                string
	ActiveBan              *ModerationBan
	UnacknowledgedWarnings int
	TotalWarnings          int
	LastWarningAt          *int64
	LastBannedAt           *int64
}

type ModerationDirectoryPage struct {
	Users  []ModerationDirectoryUser
	Total  int
	Limit  int
	Offset int
}

func validModerationAuthSub(value string) bool {
	if value == "" || len(value) > 128 || !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if unicode.IsSpace(r) || unicode.IsControl(r) || !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

func validModerationActor(value string) bool {
	if value == "" || len(value) > 160 || strings.TrimSpace(value) != value || !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if unicode.IsSpace(r) || unicode.IsControl(r) || !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

func normalizeModerationReason(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", ErrInvalidReason
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > MaxWarningReasonBytes {
		return "", ErrInvalidReason
	}
	for _, r := range trimmed {
		if unicode.IsControl(r) {
			return "", ErrInvalidReason
		}
	}
	return trimmed, nil
}

func normalizeOptionalModerationReason(raw *string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	clean, err := normalizeModerationReason(*raw)
	if err != nil {
		return nil, err
	}
	return &clean, nil
}

func itoa(value int) string {
	if value == 0 {
		return "0"
	}
	negative := value < 0
	if negative {
		value = -value
	}
	var buf [20]byte
	index := len(buf)
	for value > 0 {
		index--
		buf[index] = byte('0' + value%10)
		value /= 10
	}
	if negative {
		index--
		buf[index] = '-'
	}
	return string(buf[index:])
}
