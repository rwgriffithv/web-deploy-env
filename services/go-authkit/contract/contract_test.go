package contract_test

import (
	"encoding/json"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/go-authkit/contract"
)

func validPurpose() contract.Purpose {
	return contract.Purpose{
		Name: "read", Audience: "media", DefaultTTLSeconds: 60, MaxTTLSeconds: 120,
		ClaimSchema:       json.RawMessage(`{"required":["id"],"properties":{"id":{"type":"string"}}}`),
		MaxMintsPerMinute: 10,
	}
}

func TestValidate(t *testing.T) {
	for _, version := range []int{1, 2, 3} {
		value := contract.Contract{Version: version, Audience: "media", Purposes: []contract.Purpose{validPurpose()}}
		if err := value.Validate(); err != nil {
			t.Fatalf("valid version %d contract: %v", version, err)
		}
	}

	cases := map[string]func(*contract.Contract){
		"nil":         func(c *contract.Contract) { *c = contract.Contract{} },
		"version 0":   func(c *contract.Contract) { c.Version = 0 },
		"version -1":  func(c *contract.Contract) { c.Version = -1 },
		"audience":    func(c *contract.Contract) { c.Audience = "" },
		"no purposes": func(c *contract.Contract) { c.Purposes = nil },
		"name":        func(c *contract.Contract) { c.Purposes[0].Name = "" },
		"duplicate":   func(c *contract.Contract) { c.Purposes = append(c.Purposes, validPurpose()) },
		"purpose audience": func(c *contract.Contract) {
			c.Purposes[0].Audience = "other"
		},
		"ttl":       func(c *contract.Contract) { c.Purposes[0].MaxTTLSeconds = 30 },
		"mint rate": func(c *contract.Contract) { c.Purposes[0].MaxMintsPerMinute = 0 },
		"schema": func(c *contract.Contract) {
			c.Purposes[0].ClaimSchema = json.RawMessage(`{}`)
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			value := contract.Contract{Version: 1, Audience: "media", Purposes: []contract.Purpose{validPurpose()}}
			change(&value)
			if err := value.Validate(); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}
