package identity

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
)

const (
	SCIMSchemaUser                = "urn:ietf:params:scim:schemas:core:2.0:User"
	SCIMSchemaGroup               = "urn:ietf:params:scim:schemas:core:2.0:Group"
	SCIMSchemaListResponse        = "urn:ietf:params:scim:api:messages:2.0:ListResponse"
	SCIMSchemaPatchOp             = "urn:ietf:params:scim:api:messages:2.0:PatchOp"
	SCIMSchemaError               = "urn:ietf:params:scim:api:messages:2.0:Error"
	SCIMSchemaServiceProviderConf = "urn:ietf:params:scim:schemas:core:2.0:ServiceProviderConfig"
	SCIMSchemaResourceType        = "urn:ietf:params:scim:schemas:core:2.0:ResourceType"
	SCIMSchemaSchema              = "urn:ietf:params:scim:schemas:core:2.0:Schema"

	scimDefaultPageCount = 100
	scimMaxPageCount     = 200
)

// SCIMError carries an RFC 7644 §3.12 status code and optional scimType.
type SCIMError struct {
	Status   int
	SCIMType string
	Detail   string
}

func (e *SCIMError) Error() string {
	return e.Detail
}

func newSCIMError(status int, scimType, detail string) *SCIMError {
	return &SCIMError{Status: status, SCIMType: scimType, Detail: detail}
}

type SCIMUserInput struct {
	ExternalID  string
	UserName    string
	Email       string
	DisplayName string
	GivenName   string
	FamilyName  string
	Active      *bool
}

type SCIMGroupRef struct {
	Value   string
	Display string
}

type SCIMUserView struct {
	ID          string
	ExternalID  string
	UserName    string
	Email       string
	DisplayName string
	GivenName   string
	FamilyName  string
	Active      bool
	Groups      []SCIMGroupRef
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

type SCIMMemberRef struct {
	Value   string
	Display string
}

type SCIMGroupInput struct {
	ExternalID  string
	DisplayName string
	MemberIDs   []string
}

type SCIMGroupView struct {
	ID          string
	ExternalID  string
	DisplayName string
	Members     []SCIMMemberRef
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

type SCIMPatchOp struct {
	Op    string
	Path  string
	Value json.RawMessage
}

type SCIMUserList struct {
	TotalResults int
	StartIndex   int
	ItemsPerPage int
	Resources    []SCIMUserView
}

type SCIMGroupList struct {
	TotalResults int
	StartIndex   int
	ItemsPerPage int
	Resources    []SCIMGroupView
}

func normalizeSCIMPage(startIndex, count int, countProvided bool) (int, int) {
	if startIndex < 1 {
		startIndex = 1
	}
	if !countProvided {
		count = scimDefaultPageCount
	}
	if count < 0 {
		count = 0
	}
	if count > scimMaxPageCount {
		count = scimMaxPageCount
	}
	return startIndex, count
}

func normalizeSCIMUserInput(input SCIMUserInput, defaultActive bool) (SCIMUserInput, error) {
	userName := strings.TrimSpace(input.UserName)
	if userName == "" {
		return SCIMUserInput{}, newSCIMError(http.StatusBadRequest, "invalidValue", "userName is required")
	}
	if len(userName) > 255 {
		return SCIMUserInput{}, newSCIMError(http.StatusBadRequest, "invalidValue", "userName must be 255 characters or fewer")
	}
	externalID := strings.TrimSpace(input.ExternalID)
	if len(externalID) > 255 {
		return SCIMUserInput{}, newSCIMError(http.StatusBadRequest, "invalidValue", "externalId must be 255 characters or fewer")
	}
	email := strings.TrimSpace(input.Email)
	if email == "" {
		if strings.Contains(userName, "@") {
			email = userName
		} else {
			email = userName + "@scim.local"
		}
	}
	if len(email) > 255 {
		return SCIMUserInput{}, newSCIMError(http.StatusBadRequest, "invalidValue", "email must be 255 characters or fewer")
	}
	givenName := strings.TrimSpace(input.GivenName)
	familyName := strings.TrimSpace(input.FamilyName)
	displayName := strings.TrimSpace(input.DisplayName)
	if displayName == "" {
		displayName = strings.TrimSpace(strings.Join([]string{givenName, familyName}, " "))
	}
	if displayName == "" {
		displayName = userName
	}
	active := defaultActive
	if input.Active != nil {
		active = *input.Active
	}
	return SCIMUserInput{
		ExternalID:  externalID,
		UserName:    userName,
		Email:       email,
		DisplayName: truncate(displayName, 255),
		GivenName:   truncate(givenName, 255),
		FamilyName:  truncate(familyName, 255),
		Active:      &active,
	}, nil
}

func scimUserView(row models.SCIMUser, groups []SCIMGroupRef) SCIMUserView {
	if groups == nil {
		groups = []SCIMGroupRef{}
	}
	return SCIMUserView{
		ID:          row.UserID,
		ExternalID:  row.ExternalID,
		UserName:    row.UserName,
		Email:       row.Email,
		DisplayName: row.DisplayName,
		GivenName:   row.GivenName,
		FamilyName:  row.FamilyName,
		Active:      row.Active,
		Groups:      groups,
		CreatedAt:   row.CreatedAt,
		UpdatedAt:   row.UpdatedAt,
	}
}

func scimGroupView(row models.SCIMGroup, members []SCIMMemberRef) SCIMGroupView {
	if members == nil {
		members = []SCIMMemberRef{}
	}
	return SCIMGroupView{
		ID:          row.ID,
		ExternalID:  row.ExternalID,
		DisplayName: row.DisplayName,
		Members:     members,
		CreatedAt:   row.CreatedAt,
		UpdatedAt:   row.UpdatedAt,
	}
}

func parseSCIMJSONString(raw json.RawMessage) (string, bool) {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}
	return value, true
}

func parseSCIMJSONBool(raw json.RawMessage) (bool, bool) {
	var value bool
	if err := json.Unmarshal(raw, &value); err == nil {
		return value, true
	}
	var asString string
	if err := json.Unmarshal(raw, &asString); err == nil {
		return parseSCIMBoolString(asString)
	}
	return false, false
}

func extractSCIMEmailFromJSON(raw json.RawMessage) (string, bool) {
	if asString, ok := parseSCIMJSONString(raw); ok {
		return strings.TrimSpace(asString), true
	}
	var list []struct {
		Value   string `json:"value"`
		Primary bool   `json:"primary"`
	}
	if err := json.Unmarshal(raw, &list); err == nil {
		fallback := ""
		for _, item := range list {
			value := strings.TrimSpace(item.Value)
			if value == "" {
				continue
			}
			if item.Primary {
				return value, true
			}
			if fallback == "" {
				fallback = value
			}
		}
		return fallback, true
	}
	var single struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(raw, &single); err == nil {
		return strings.TrimSpace(single.Value), true
	}
	return "", false
}

func extractSCIMMemberIDsFromJSON(raw json.RawMessage) ([]string, error) {
	var list []struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(raw, &list); err == nil {
		ids := make([]string, 0, len(list))
		for _, item := range list {
			if value := strings.TrimSpace(item.Value); value != "" {
				ids = append(ids, value)
			}
		}
		return ids, nil
	}
	var single struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(raw, &single); err == nil && strings.TrimSpace(single.Value) != "" {
		return []string{strings.TrimSpace(single.Value)}, nil
	}
	return nil, newSCIMError(http.StatusBadRequest, "invalidValue", "members value must be a list of member references with value")
}

func sortedMapKeys(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func dedupeStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		result = append(result, trimmed)
	}
	return result
}
