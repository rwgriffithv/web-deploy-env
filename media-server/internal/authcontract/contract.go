// Package authcontract owns the media service's capability contract. The
// deployment seed copies these purposes into auth; media never reads the auth
// purpose registry at runtime. The contract is code, so changing it is a
// deploy rather than a runtime setting.
package authcontract

import (
	"encoding/json"

	"github.com/rwgriffithv/web-deploy-env/go-authkit/contract"
)

const (
	// Version is the wire version of the media capability contract.
	Version = 1
	// Audience is the JWT audience for every media capability.
	Audience = "media"

	PurposeReadAsset     = "media_read_asset"
	PurposeReadReference = "media_read_reference"
	PurposeReadNamespace = "media_read_namespace"
	PurposeUpload        = "media_upload"

	// MaxUploadClaimBytes is the absolute schema bound for an upload claim.
	// The deployment's live max_upload_mb setting is normally much lower.
	MaxUploadClaimBytes = 10 * 1024 * 1024 * 1024
)

const (
	assetSchema = `{
		"required": ["asset_id"],
		"properties": {
			"asset_id": {"type": "string", "pattern": "^[a-f0-9]{64}$"},
			"file": {"type": "string", "maxLength": 128}
		}
	}`

	referenceSchema = `{
		"required": ["namespace", "key"],
		"properties": {
			"namespace": {"type": "string", "pattern": "^[a-z0-9][a-z0-9_-]{0,63}$"},
			"key": {"type": "string", "pattern": "^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$"},
			"file": {"type": "string", "maxLength": 128}
		}
	}`

	namespaceSchema = `{
		"required": ["namespace"],
		"properties": {
			"namespace": {"type": "string", "pattern": "^[a-z0-9][a-z0-9_-]{0,63}$"},
			"prefix": {"type": "string", "pattern": "^[A-Za-z0-9._:-]{0,127}$"},
			"file": {"type": "string", "maxLength": 128}
		}
	}`

	uploadSchema = `{
		"required": ["max_bytes", "visibility"],
		"properties": {
			"max_bytes": {"type": "integer", "minimum": 1, "maximum": 10737418240},
			"visibility": {"type": "string", "enum": ["public", "private"]},
			"kind": {"type": "string", "enum": ["image", "video", "audio", "document"]}
		}
	}`
)

var purposes = []contract.Purpose{
	{
		Name:                 PurposeReadAsset,
		Description:          "Read one referenced asset and its derivatives.",
		Audience:             Audience,
		DefaultTTLSeconds:    600,
		MaxTTLSeconds:        3600,
		ClaimSchema:          json.RawMessage(assetSchema),
		Revocable:            false,
		RequireIntrospection: false,
		MaxMintsPerMinute:    6000,
	},
	{
		Name:                 PurposeReadReference,
		Description:          "Read the asset currently referenced by a namespace/key.",
		Audience:             Audience,
		DefaultTTLSeconds:    600,
		MaxTTLSeconds:        3600,
		ClaimSchema:          json.RawMessage(referenceSchema),
		Revocable:            false,
		RequireIntrospection: false,
		MaxMintsPerMinute:    6000,
	},
	{
		Name:                 PurposeReadNamespace,
		Description:          "Read referenced assets in a namespace and optional key prefix.",
		Audience:             Audience,
		DefaultTTLSeconds:    600,
		MaxTTLSeconds:        3600,
		ClaimSchema:          json.RawMessage(namespaceSchema),
		Revocable:            false,
		RequireIntrospection: false,
		MaxMintsPerMinute:    6000,
	},
	{
		Name:                 PurposeUpload,
		Description:          "Perform one bounded resumable upload.",
		Audience:             Audience,
		DefaultTTLSeconds:    900,
		MaxTTLSeconds:        3600,
		ClaimSchema:          json.RawMessage(uploadSchema),
		Revocable:            false,
		RequireIntrospection: false,
		MaxMintsPerMinute:    600,
	},
}

// Contract returns the versioned media capability contract.
func Contract() contract.Contract {
	// Copy the slice so callers cannot mutate the compiled contract.
	copied := make([]contract.Purpose, len(purposes))
	copy(copied, purposes)
	return contract.Contract{Version: Version, Audience: Audience, Purposes: copied}
}

// Purpose returns one purpose definition by name.
func Purpose(name string) (*contract.Purpose, bool) {
	for i := range purposes {
		if purposes[i].Name == name {
			purpose := purposes[i]
			return &purpose, true
		}
	}
	return nil, false
}

// IsReadPurpose reports whether name is one of the read purposes.
func IsReadPurpose(name string) bool {
	switch name {
	case PurposeReadAsset, PurposeReadReference, PurposeReadNamespace:
		return true
	default:
		return false
	}
}

// RequiresIntrospection reports whether any purpose needs the auth
// introspection credential.
func RequiresIntrospection() bool {
	for i := range purposes {
		if purposes[i].RequireIntrospection {
			return true
		}
	}
	return false
}
