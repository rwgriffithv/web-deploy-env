package authcap

import (
	"testing"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/authcontract"
)

func TestMessageContractIsFivePurposes(t *testing.T) {
	value := authcontract.Contract()
	if value.Version != 3 || value.Audience != "message" || len(value.Purposes) != 5 {
		t.Fatalf("unexpected contract %+v", value)
	}
	if err := value.Validate(); err != nil {
		t.Fatalf("message contract failed shared structural validation: %v", err)
	}
	names := map[string]bool{}
	for _, purpose := range value.Purposes {
		names[purpose.Name] = true
	}
	for _, name := range []string{
		authcontract.PurposeBox,
		authcontract.PurposeSend,
		authcontract.PurposeNotifications,
		authcontract.PurposeGroupManage,
		authcontract.PurposeModeration,
	} {
		if !names[name] {
			t.Fatalf("missing purpose %q in %+v", name, value)
		}
	}
}

func TestMessageContractRejectsInvalidShape(t *testing.T) {
	versionZero := authcontract.Contract()
	versionZero.Version = 0
	if err := versionZero.Validate(); err == nil {
		t.Fatal("version 0 contract accepted")
	}
	malformed := authcontract.Contract()
	malformed.Purposes[0].ClaimSchema = []byte("{")
	if err := malformed.Validate(); err == nil {
		t.Fatal("malformed claim schema accepted")
	}
}
