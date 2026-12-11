package httpapi

type putReferenceRequest struct {
	AssetID field[string] `json:"assetId"`
	Payload field[any]    `json:"payload"`
}
