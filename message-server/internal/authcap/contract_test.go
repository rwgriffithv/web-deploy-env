package authcap

import (
	"testing"

	"github.com/rwgriffithv/web-deploy-env/message-server/internal/authcontract"
)

func TestMessageContractIsFourPurposes(t *testing.T) {
	value := authcontract.Contract()
	if value.Version != 2 || value.Audience != "message" || len(value.Purposes) != 4 {
		t.Fatalf("unexpected contract %+v", value)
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
	} {
		if !names[name] {
			t.Fatalf("missing purpose %q in %+v", name, value)
		}
	}
}
