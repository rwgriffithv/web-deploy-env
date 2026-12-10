package httpapi

import "encoding/json"

type signMediaRequest struct {
	File field[string]      `json:"file"`
	TTL  field[json.Number] `json:"ttl"`
}

type createUploadGrantRequest struct {
	MaxBytes field[json.Number] `json:"maxBytes"`
	TTL      field[json.Number] `json:"ttl"`
}

type putReferenceRequest struct {
	AssetID field[string] `json:"assetId"`
	Payload field[any]    `json:"payload"`
}
