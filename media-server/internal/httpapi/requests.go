package httpapi

import "encoding/json"

type putReferenceRequest struct {
	AssetID field[string]            `json:"assetId"`
	Payload field[any]               `json:"payload"`
	Tags    field[[]json.RawMessage] `json:"tags"`
}

type referenceTagsRequest struct {
	TagIDs   field[[]json.RawMessage] `json:"tagIds"`
	TagNames field[[]json.RawMessage] `json:"tagNames"`
}

type createTagRequest struct {
	Namespace field[string] `json:"namespace"`
	Name      field[string] `json:"name"`
}

type renameTagRequest struct {
	Name field[string] `json:"name"`
}
