// Package authcontract owns the message service's capability contract. The
// deployment seed copies these purposes into auth; message-server never reads
// the auth purpose registry at runtime.
package authcontract

import (
	"encoding/json"

	"github.com/rwgriffithv/web-deploy-env/services/go-authkit/contract"
)

const (
	// Version is the wire version of the message capability contract.
	Version = 3
	// Audience is the JWT audience for every message capability.
	Audience = "message"

	PurposeBox           = "message_box"
	PurposeSend          = "message_send"
	PurposeNotifications = "message_notifications"
	PurposeGroupManage   = "message_group_manage"
	PurposeModeration    = "message_moderation"

	// MaxRecipients is the absolute schema bound for the unified send budget.
	MaxRecipients = 1_000_000
	// MaxGroupMembers is the absolute schema bound for group membership limits.
	MaxGroupMembers = 1_000_000
)

const (
	boxSchema = `{
		"required": ["box"],
		"properties": {
			"box": {"type": "string", "enum": ["inbox", "outbox", "both", "none"]},
			"group_scope": {"type": "string", "enum": ["member", "all"]}
		}
	}`

	sendSchema = `{
		"required": ["max_recipients"],
		"properties": {
			"max_recipients": {"type": "integer", "minimum": 1, "maximum": 1000000}
		}
	}`

	addressSchema = `{
		"required": ["action"],
		"properties": {
			"action": {"type": "string", "enum": ["manage"]}
		}
	}`

	groupManageSchema = `{
		"required": ["scope", "max_members"],
		"properties": {
			"scope": {"type": "string", "enum": ["owned"]},
			"max_members": {"type": "integer", "minimum": 1, "maximum": 1000000}
		}
	}`

	moderationSchema = `{
		"required": ["action"],
		"properties": {
			"action": {"type": "string", "enum": ["status", "acknowledge"]}
		}
	}`
)

var purposes = []contract.Purpose{
	{
		Name:                 PurposeBox,
		Description:          "List, read, update, and soft-delete the subject's own inbox/outbox and read durable groups and threads within the granted scope.",
		Audience:             Audience,
		DefaultTTLSeconds:    600,
		MaxTTLSeconds:        3600,
		ClaimSchema:          json.RawMessage(boxSchema),
		Revocable:            false,
		RequireIntrospection: false,
		MaxMintsPerMinute:    6000,
	},
	{
		Name:                 PurposeSend,
		Description:          "Prepare and send one logical message to immediate recipients, a group/thread snapshot, or a staged explicit audience, with a total delivery budget of max_recipients enforced at add, seal, and send.",
		Audience:             Audience,
		DefaultTTLSeconds:    900,
		MaxTTLSeconds:        3600,
		ClaimSchema:          json.RawMessage(sendSchema),
		Revocable:            false,
		RequireIntrospection: false,
		MaxMintsPerMinute:    600,
	},
	{
		Name:                 PurposeNotifications,
		Description:          "Manage the subject's notification address, confirmation, and recipient notification preferences.",
		Audience:             Audience,
		DefaultTTLSeconds:    600,
		MaxTTLSeconds:        3600,
		ClaimSchema:          json.RawMessage(addressSchema),
		Revocable:            false,
		RequireIntrospection: false,
		MaxMintsPerMinute:    600,
	},
	{
		Name:                 PurposeGroupManage,
		Description:          "Create, update, delete, and manage members of owned durable groups within max_members.",
		Audience:             Audience,
		DefaultTTLSeconds:    900,
		MaxTTLSeconds:        3600,
		ClaimSchema:          json.RawMessage(groupManageSchema),
		Revocable:            false,
		RequireIntrospection: false,
		MaxMintsPerMinute:    600,
	},
	{
		Name:                 PurposeModeration,
		Description:          "Read the subject's own moderation status and acknowledge the subject's own warnings.",
		Audience:             Audience,
		DefaultTTLSeconds:    600,
		MaxTTLSeconds:        3600,
		ClaimSchema:          json.RawMessage(moderationSchema),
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
