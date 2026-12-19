package authcap

import (
	"testing"

	"github.com/rwgriffithv/web-deploy-env/go-authkit/contract"

	"github.com/rwgriffithv/web-deploy-env/message-server/internal/authcontract"
)

func TestValidateContractPinsV2FourPurposes(t *testing.T) {
	value := authcontract.Contract()
	if value.Version != 2 || len(value.Purposes) != 4 {
		t.Fatalf("unexpected contract %+v", value)
	}
	if err := validateContract(value); err != nil {
		t.Fatalf("valid contract rejected: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(*contract.Contract)
	}{
		{"wrong version", func(c *contract.Contract) { c.Version = 1 }},
		{"wrong audience", func(c *contract.Contract) { c.Audience = "other" }},
		{"empty purposes", func(c *contract.Contract) { c.Purposes = nil }},
		{"duplicate purpose", func(c *contract.Contract) { c.Purposes[1].Name = c.Purposes[0].Name }},
		{"purpose audience", func(c *contract.Contract) { c.Purposes[0].Audience = "other" }},
		{"bad ttl", func(c *contract.Contract) { c.Purposes[0].DefaultTTLSeconds = 0 }},
		{"bad max ttl", func(c *contract.Contract) { c.Purposes[0].MaxTTLSeconds = 1 }},
		{"bad mints", func(c *contract.Contract) { c.Purposes[0].MaxMintsPerMinute = 0 }},
		{"bad schema", func(c *contract.Contract) { c.Purposes[0].ClaimSchema = []byte(`{"type":"not"}`) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			copyValue := authcontract.Contract()
			tc.mutate(&copyValue)
			if err := validateContract(copyValue); err == nil {
				t.Fatalf("invalid contract accepted: %+v", copyValue)
			}
		})
	}
}
