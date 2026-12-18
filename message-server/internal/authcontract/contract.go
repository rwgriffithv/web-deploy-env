// Package authcontract owns the message service's capability contract. The
// deployment seed copies these purposes into auth; message-server never reads
// the auth purpose registry at runtime.
package authcontract

import (
	"encoding/json"

	"github.com/rwgriffithv/web-deploy-env/go-authkit/contract"
)

const (
	// Version is the wire version of the message capability contract.
	Version = 1
	// Audience is the JWT audience for every message capability.
	Audience = "message"

	PurposeRead    = "message_read"
	PurposeSend    = "message_send"
	PurposeAddress = "message_address"

	// MaxRecipients is the absolute schema bound for a send request.
	MaxRecipients = 100
)

const (
	readSchema = `{
		"required": ["box"],
		"properties": {
			"box": {"type": "string", "enum": ["inbox", "outbox", "both"]}
		}
	}`

	sendSchema = `{
		"required": ["max_recipients"],
		"properties": {
			"max_recipients": {"type": "integer", "minimum": 1, "maximum": 100}
		}
	}`

	addressSchema = `{
		"required": ["action"],
		"properties": {
			"action": {"type": "string", "enum": ["manage"]}
		}
	}`
)

var purposes = []contract.Purpose{
	{
		Name:                 PurposeRead,
		Description:          "List, read, update, and soft-delete the subject's own inbox and outbox.",
		Audience:             Audience,
		DefaultTTLSeconds:    600,
		MaxTTLSeconds:        3600,
		ClaimSchema:          json.RawMessage(readSchema),
		Revocable:            false,
		RequireIntrospection: false,
		MaxMintsPerMinute:    6000,
	},
	{
		Name:                 PurposeSend,
		Description:          "Send messages to up to max_recipients recipients as the subject.",
		Audience:             Audience,
		DefaultTTLSeconds:    900,
		MaxTTLSeconds:        3600,
		ClaimSchema:          json.RawMessage(sendSchema),
		Revocable:            false,
		RequireIntrospection: false,
		MaxMintsPerMinute:    600,
	},
	{
		Name:                 PurposeAddress,
		Description:          "Manage the subject's forwarding address, confirmation, and forwarding preference.",
		Audience:             Audience,
		DefaultTTLSeconds:    600,
		MaxTTLSeconds:        3600,
		ClaimSchema:          json.RawMessage(addressSchema),
		Revocable:            false,
		RequireIntrospection: false,
		MaxMintsPerMinute:    600,
	},
}

// Contract returns the versioned message capability contract.
func Contract() contract.Contract {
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

// IsPurpose reports whether name is one of the message purposes.
func IsPurpose(name string) bool {
	_, ok := Purpose(name)
	return ok
}
