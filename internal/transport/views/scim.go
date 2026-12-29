package views

import (
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/identity"
)

func CreateSCIMTokenInput(input httpapi.SCIMTokenCreateRequest) identity.CreateSCIMTokenInput {
	return identity.CreateSCIMTokenInput{
		Name:      input.Name,
		ExpiresAt: input.ExpiresAt,
	}
}

func SCIMToken(view identity.SCIMTokenView) httpapi.SCIMToken {
	return httpapi.SCIMToken{
		ID:          view.ID,
		Name:        view.Name,
		TokenPrefix: view.TokenPrefix,
		CreatedBy:   view.CreatedBy,
		ExpiresAt:   view.ExpiresAt,
		RevokedAt:   view.RevokedAt,
		LastUsedAt:  view.LastUsedAt,
		CreatedAt:   view.CreatedAt,
	}
}

func SCIMTokens(rows []identity.SCIMTokenView) []httpapi.SCIMToken {
	items := make([]httpapi.SCIMToken, 0, len(rows))
	for _, row := range rows {
		items = append(items, SCIMToken(row))
	}
	return items
}

func SCIMUserInput(req httpapi.SCIMUserWriteRequest) identity.SCIMUserInput {
	email := ""
	for _, item := range req.Emails {
		value := strings.TrimSpace(item.Value)
		if value == "" {
			continue
		}
		if item.Primary {
			email = value
			break
		}
		if email == "" {
			email = value
		}
	}
	givenName := ""
	familyName := ""
	displayName := strings.TrimSpace(req.DisplayName)
	if req.Name != nil {
		givenName = strings.TrimSpace(req.Name.GivenName)
		familyName = strings.TrimSpace(req.Name.FamilyName)
		if displayName == "" {
			displayName = strings.TrimSpace(req.Name.Formatted)
		}
	}
	return identity.SCIMUserInput{
		ExternalID:  strings.TrimSpace(req.ExternalID),
		UserName:    strings.TrimSpace(req.UserName),
		Email:       email,
		DisplayName: displayName,
		GivenName:   givenName,
		FamilyName:  familyName,
		Active:      req.Active,
	}
}

func SCIMGroupInput(req httpapi.SCIMGroupWriteRequest) identity.SCIMGroupInput {
	members := make([]string, 0, len(req.Members))
	for _, member := range req.Members {
		if value := strings.TrimSpace(member.Value); value != "" {
			members = append(members, value)
		}
	}
	return identity.SCIMGroupInput{
		ExternalID:  strings.TrimSpace(req.ExternalID),
		DisplayName: strings.TrimSpace(req.DisplayName),
		MemberIDs:   members,
	}
}

func SCIMPatchOps(req httpapi.SCIMPatchRequest) []identity.SCIMPatchOp {
	ops := make([]identity.SCIMPatchOp, 0, len(req.Operations))
	for _, op := range req.Operations {
		ops = append(ops, identity.SCIMPatchOp{
			Op:    op.Op,
			Path:  op.Path,
			Value: op.Value,
		})
	}
	return ops
}

func SCIMUser(view identity.SCIMUserView, baseURL string) httpapi.SCIMUser {
	baseURL = strings.TrimRight(baseURL, "/")
	groups := make([]httpapi.SCIMGroupRef, 0, len(view.Groups))
	for _, group := range view.Groups {
		groups = append(groups, httpapi.SCIMGroupRef{
			Value:   group.Value,
			Ref:     baseURL + "/Groups/" + group.Value,
			Display: group.Display,
		})
	}
	var name *httpapi.SCIMName
	if view.GivenName != "" || view.FamilyName != "" || view.DisplayName != "" {
		name = &httpapi.SCIMName{
			Formatted:  view.DisplayName,
			GivenName:  view.GivenName,
			FamilyName: view.FamilyName,
		}
	}
	emails := []httpapi.SCIMEmail{}
	if view.Email != "" {
		emails = append(emails, httpapi.SCIMEmail{
			Value:   view.Email,
			Type:    "work",
			Primary: true,
		})
	}
	return httpapi.SCIMUser{
		Schemas:     []string{identity.SCIMSchemaUser},
		ID:          view.ID,
		ExternalID:  view.ExternalID,
		UserName:    view.UserName,
		DisplayName: view.DisplayName,
		Name:        name,
		Emails:      emails,
		Active:      view.Active,
		Groups:      groups,
		Meta: httpapi.SCIMMeta{
			ResourceType: "User",
			Created:      formatSCIMTime(view.CreatedAt),
			LastModified: formatSCIMTime(view.UpdatedAt),
			Location:     baseURL + "/Users/" + view.ID,
		},
	}
}

func SCIMUserList(list identity.SCIMUserList, baseURL string) httpapi.SCIMUserListResponse {
	resources := make([]httpapi.SCIMUser, 0, len(list.Resources))
	for _, item := range list.Resources {
		resources = append(resources, SCIMUser(item, baseURL))
	}
	return httpapi.SCIMUserListResponse{
		Schemas:      []string{identity.SCIMSchemaListResponse},
		TotalResults: list.TotalResults,
		StartIndex:   list.StartIndex,
		ItemsPerPage: list.ItemsPerPage,
		Resources:    resources,
	}
}

func SCIMGroup(view identity.SCIMGroupView, baseURL string) httpapi.SCIMGroup {
	baseURL = strings.TrimRight(baseURL, "/")
	members := make([]httpapi.SCIMMemberRef, 0, len(view.Members))
	for _, member := range view.Members {
		members = append(members, httpapi.SCIMMemberRef{
			Value:   member.Value,
			Ref:     baseURL + "/Users/" + member.Value,
			Display: member.Display,
		})
	}
	return httpapi.SCIMGroup{
		Schemas:     []string{identity.SCIMSchemaGroup},
		ID:          view.ID,
		ExternalID:  view.ExternalID,
		DisplayName: view.DisplayName,
		Members:     members,
		Meta: httpapi.SCIMMeta{
			ResourceType: "Group",
			Created:      formatSCIMTime(view.CreatedAt),
			LastModified: formatSCIMTime(view.UpdatedAt),
			Location:     baseURL + "/Groups/" + view.ID,
		},
	}
}

func SCIMGroupList(list identity.SCIMGroupList, baseURL string) httpapi.SCIMGroupListResponse {
	resources := make([]httpapi.SCIMGroup, 0, len(list.Resources))
	for _, item := range list.Resources {
		resources = append(resources, SCIMGroup(item, baseURL))
	}
	return httpapi.SCIMGroupListResponse{
		Schemas:      []string{identity.SCIMSchemaListResponse},
		TotalResults: list.TotalResults,
		StartIndex:   list.StartIndex,
		ItemsPerPage: list.ItemsPerPage,
		Resources:    resources,
	}
}

func formatSCIMTime(ts time.Time) string {
	if ts.IsZero() {
		return ""
	}
	return ts.UTC().Format(time.RFC3339)
}
