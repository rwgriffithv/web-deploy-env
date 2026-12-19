package authcap

import (
	"testing"

	"github.com/rwgriffithv/web-deploy-env/message-server/internal/authcontract"
)

func TestMessageContractIsFourPurposes(t *testing.T) {
	value := authcontract.Contract()
	if err := value.Validate(); err != nil {
		t.Fatalf("valid contract rejected: %v", err)
	}
	if len(value.Purposes) != 4 {
		t.Fatalf("unexpected contract %+v", value)
	}
	names := map[string]bool{}
	for _, purpose := range value.Purposes {
		names[purpose.Name] = true
	}
	for _, name := range []string{
		authcontract.PurposeRead,
		authcontract.PurposeSend,
		authcontract.PurposeAddress,
		authcontract.PurposeGroupManage,
	} {
		if !names[name] {
			t.Fatalf("missing purpose %q in %+v", name, value)
		}
	}
}
