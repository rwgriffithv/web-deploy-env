// Package contract defines the versioned purpose contract a resource service
// publishes to the deployment seed. The service owns the contract; the seed
// copies it into auth and fails on drift.
package contract

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/rwgriffithv/web-deploy-env/go-authkit/capability"
)

type Purpose struct {
	Name                 string          `json:"name"`
	Description          string          `json:"description,omitempty"`
	Audience             string          `json:"audience"`
	DefaultTTLSeconds    int             `json:"defaultTtlSeconds"`
	MaxTTLSeconds        int             `json:"maxTtlSeconds"`
	ClaimSchema          json.RawMessage `json:"claimSchema"`
	Revocable            bool            `json:"revocable"`
	RequireIntrospection bool            `json:"requireIntrospection"`
	MaxMintsPerMinute    int             `json:"maxMintsPerMinute"`
}

type Contract struct {
	Version  int       `json:"version"`
	Audience string    `json:"audience"`
	Purposes []Purpose `json:"purposes"`
}

func (c *Contract) Validate() error {
	if c == nil {
		return errors.New("contract is required")
	}
	if c.Version != 1 {
		return fmt.Errorf("unsupported contract version %d", c.Version)
	}
	if c.Audience == "" {
		return errors.New("contract audience is required")
	}
	if len(c.Purposes) == 0 {
		return errors.New("contract must define at least one purpose")
	}
	seen := map[string]struct{}{}
	for i := range c.Purposes {
		purpose := &c.Purposes[i]
		if purpose.Name == "" {
			return errors.New("purpose name is required")
		}
		if _, exists := seen[purpose.Name]; exists {
			return fmt.Errorf("duplicate purpose %q", purpose.Name)
		}
		seen[purpose.Name] = struct{}{}
		if purpose.Audience != c.Audience {
			return fmt.Errorf("purpose %q audience %q does not match contract audience %q", purpose.Name, purpose.Audience, c.Audience)
		}
		if purpose.DefaultTTLSeconds < 1 || purpose.MaxTTLSeconds < purpose.DefaultTTLSeconds {
			return fmt.Errorf("purpose %q has invalid TTL bounds", purpose.Name)
		}
		if purpose.MaxMintsPerMinute < 1 {
			return fmt.Errorf("purpose %q has an invalid mint rate", purpose.Name)
		}
		if len(purpose.ClaimSchema) == 0 {
			return fmt.Errorf("purpose %q has no claim schema", purpose.Name)
		}
		if _, err := capability.ParseSchema(string(purpose.ClaimSchema)); err != nil {
			return fmt.Errorf("purpose %q claim schema: %w", purpose.Name, err)
		}
	}
	return nil
}
