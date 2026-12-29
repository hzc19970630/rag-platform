package views

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/identity"
)

func TestSCIMViewMappers(t *testing.T) {
	now := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	expires := now.Add(24 * time.Hour)

	in := CreateSCIMTokenInput(httpapi.SCIMTokenCreateRequest{Name: "Okta", ExpiresAt: &expires})
	if in.Name != "Okta" || in.ExpiresAt == nil || !in.ExpiresAt.Equal(expires) {
		t.Fatalf("CreateSCIMTokenInput = %+v", in)
	}

	tokens := SCIMTokens([]identity.SCIMTokenView{{
		ID: "sct-1", Name: "Okta", TokenPrefix: "scim_1234", CreatedBy: "owner-1",
		ExpiresAt: &expires, CreatedAt: now,
	}})
	if len(tokens) != 1 || tokens[0].ID != "sct-1" || tokens[0].TokenPrefix != "scim_1234" {
		t.Fatalf("SCIMTokens = %+v", tokens)
	}

	active := true
	userInput := SCIMUserInput(httpapi.SCIMUserWriteRequest{
		ExternalID: "ext-1",
		UserName:   "alice@corp.test",
		Name:       &httpapi.SCIMName{Formatted: "Alice Smith", GivenName: "Alice", FamilyName: "Smith"},
		Emails: []httpapi.SCIMEmail{
			{Value: "alt@corp.test", Primary: false},
			{Value: "alice@corp.test", Primary: true},
		},
		Active: &active,
	})
	if userInput.Email != "alice@corp.test" || userInput.DisplayName != "Alice Smith" || userInput.GivenName != "Alice" || userInput.FamilyName != "Smith" {
		t.Fatalf("SCIMUserInput = %+v", userInput)
	}

	groupInput := SCIMGroupInput(httpapi.SCIMGroupWriteRequest{
		ExternalID:  "grp-ext",
		DisplayName: "Admins",
		Members:     []httpapi.SCIMMemberRef{{Value: "usr-1"}, {Value: "  "}},
	})
	if groupInput.DisplayName != "Admins" || len(groupInput.MemberIDs) != 1 || groupInput.MemberIDs[0] != "usr-1" {
		t.Fatalf("SCIMGroupInput = %+v", groupInput)
	}

	ops := SCIMPatchOps(httpapi.SCIMPatchRequest{
		Operations: []httpapi.SCIMPatchOperation{{Op: "replace", Path: "active", Value: json.RawMessage("false")}},
	})
	if len(ops) != 1 || ops[0].Op != "replace" || ops[0].Path != "active" {
		t.Fatalf("SCIMPatchOps = %+v", ops)
	}

	userList := SCIMUserList(identity.SCIMUserList{
		TotalResults: 1, StartIndex: 1, ItemsPerPage: 1,
		Resources: []identity.SCIMUserView{{
			ID: "usr-1", ExternalID: "ext-1", UserName: "alice@corp.test", Email: "alice@corp.test",
			DisplayName: "Alice Smith", GivenName: "Alice", FamilyName: "Smith", Active: true,
			Groups:    []identity.SCIMGroupRef{{Value: "scg-1", Display: "Admins"}},
			CreatedAt: now, UpdatedAt: now,
		}},
	}, "https://rag.example/api/v1/scim/v2/")
	if userList.TotalResults != 1 || len(userList.Resources) != 1 {
		t.Fatalf("SCIMUserList = %+v", userList)
	}
	user := userList.Resources[0]
	if user.Meta.Location != "https://rag.example/api/v1/scim/v2/Users/usr-1" ||
		len(user.Groups) != 1 || user.Groups[0].Ref != "https://rag.example/api/v1/scim/v2/Groups/scg-1" {
		t.Fatalf("SCIMUser = %+v", user)
	}

	groupList := SCIMGroupList(identity.SCIMGroupList{
		TotalResults: 1, StartIndex: 1, ItemsPerPage: 1,
		Resources: []identity.SCIMGroupView{{
			ID: "scg-1", ExternalID: "grp-ext", DisplayName: "Admins",
			Members:   []identity.SCIMMemberRef{{Value: "usr-1", Display: "Alice Smith"}},
			CreatedAt: now, UpdatedAt: now,
		}},
	}, "https://rag.example/api/v1/scim/v2")
	if groupList.TotalResults != 1 || len(groupList.Resources) != 1 {
		t.Fatalf("SCIMGroupList = %+v", groupList)
	}
	group := groupList.Resources[0]
	if group.Meta.Location != "https://rag.example/api/v1/scim/v2/Groups/scg-1" ||
		len(group.Members) != 1 || group.Members[0].Ref != "https://rag.example/api/v1/scim/v2/Users/usr-1" {
		t.Fatalf("SCIMGroup = %+v", group)
	}
}
