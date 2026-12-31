package httpapi

import "encoding/json"

type putReferenceRequest struct {
	AssetID field[string]            `json:"assetId"`
	Payload field[any]               `json:"payload"`
	TagIDs  field[[]json.RawMessage] `json:"tagIds"`
}

type referenceTagsRequest struct {
	TagIDs field[[]json.RawMessage] `json:"tagIds"`
}

type createTagRequest struct {
	Namespace field[string] `json:"namespace"`
	Name      field[string] `json:"name"`
}

type renameTagRequest struct {
	Name field[string] `json:"name"`
}
