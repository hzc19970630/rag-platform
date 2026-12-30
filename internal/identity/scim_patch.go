package identity

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"

	"github.com/hzc19970630/rag-platform/internal/platform/persistence/models"
)

var scimMemberValuePathPattern = regexp.MustCompile(`(?i)^members\[\s*value\s+eq\s+(?:"([^"]+)"|'([^']+)')\s*\]$`)

func applySCIMUserPatchOps(current models.SCIMUser, ops []SCIMPatchOp) (SCIMUserInput, error) {
	active := current.Active
	state := SCIMUserInput{
		ExternalID:  current.ExternalID,
		UserName:    current.UserName,
		Email:       current.Email,
		DisplayName: current.DisplayName,
		GivenName:   current.GivenName,
		FamilyName:  current.FamilyName,
		Active:      &active,
	}
	for _, operation := range ops {
		op := strings.ToLower(strings.TrimSpace(operation.Op))
		if op != "add" && op != "replace" && op != "remove" {
			return SCIMUserInput{}, newSCIMError(http.StatusBadRequest, "invalidSyntax", fmt.Sprintf("unsupported patch op %q", operation.Op))
		}
		path := strings.TrimSpace(operation.Path)
		if path == "" {
			if op == "remove" {
				return SCIMUserInput{}, newSCIMError(http.StatusBadRequest, "noTarget", "remove operation requires a path")
			}
			var payload map[string]json.RawMessage
			if err := json.Unmarshal(operation.Value, &payload); err != nil {
				return SCIMUserInput{}, newSCIMError(http.StatusBadRequest, "invalidSyntax", "pathless patch value must be a JSON object")
			}
			keys := sortedMapKeys(payload)
			for _, key := range keys {
				if err := applySCIMUserFieldPatch(&state, op, key, payload[key]); err != nil {
					return SCIMUserInput{}, err
				}
			}
			continue
		}
		if err := applySCIMUserFieldPatch(&state, op, path, operation.Value); err != nil {
			return SCIMUserInput{}, err
		}
	}
	return state, nil
}

func applySCIMUserFieldPatch(state *SCIMUserInput, op, rawPath string, rawValue json.RawMessage) error {
	path := normalizeSCIMFilterAttr(rawPath)
	switch path {
	case "active":
		if op == "remove" {
			return newSCIMError(http.StatusBadRequest, "mutability", "active cannot be removed")
		}
		value, ok := parseSCIMJSONBool(rawValue)
		if !ok {
			return newSCIMError(http.StatusBadRequest, "invalidValue", "active must be a boolean")
		}
		state.Active = &value
	case "username":
		if op == "remove" {
			return newSCIMError(http.StatusBadRequest, "mutability", "userName cannot be removed")
		}
		value, ok := parseSCIMJSONString(rawValue)
		if !ok || strings.TrimSpace(value) == "" {
			return newSCIMError(http.StatusBadRequest, "invalidValue", "userName must be a non-empty string")
		}
		state.UserName = strings.TrimSpace(value)
	case "externalid":
		if op == "remove" {
			state.ExternalID = ""
			return nil
		}
		value, ok := parseSCIMJSONString(rawValue)
		if !ok {
			return newSCIMError(http.StatusBadRequest, "invalidValue", "externalId must be a string")
		}
		state.ExternalID = strings.TrimSpace(value)
	case "displayname":
		if op == "remove" {
			state.DisplayName = ""
			return nil
		}
		value, ok := parseSCIMJSONString(rawValue)
		if !ok {
			return newSCIMError(http.StatusBadRequest, "invalidValue", "displayName must be a string")
		}
		state.DisplayName = strings.TrimSpace(value)
	case "name":
		if op == "remove" {
			state.GivenName = ""
			state.FamilyName = ""
			return nil
		}
		var nameObj struct {
			Formatted  string `json:"formatted"`
			GivenName  string `json:"givenName"`
			FamilyName string `json:"familyName"`
		}
		if err := json.Unmarshal(rawValue, &nameObj); err != nil {
			return newSCIMError(http.StatusBadRequest, "invalidValue", "name must be an object")
		}
		if strings.TrimSpace(nameObj.GivenName) != "" || op == "replace" {
			state.GivenName = strings.TrimSpace(nameObj.GivenName)
		}
		if strings.TrimSpace(nameObj.FamilyName) != "" || op == "replace" {
			state.FamilyName = strings.TrimSpace(nameObj.FamilyName)
		}
		if strings.TrimSpace(nameObj.Formatted) != "" && state.DisplayName == "" {
			state.DisplayName = strings.TrimSpace(nameObj.Formatted)
		}
	case "name.givenname":
		if op == "remove" {
			state.GivenName = ""
			return nil
		}
		value, ok := parseSCIMJSONString(rawValue)
		if !ok {
			return newSCIMError(http.StatusBadRequest, "invalidValue", "name.givenName must be a string")
		}
		state.GivenName = strings.TrimSpace(value)
	case "name.familyname":
		if op == "remove" {
			state.FamilyName = ""
			return nil
		}
		value, ok := parseSCIMJSONString(rawValue)
		if !ok {
			return newSCIMError(http.StatusBadRequest, "invalidValue", "name.familyName must be a string")
		}
		state.FamilyName = strings.TrimSpace(value)
	case "name.formatted":
		if op == "remove" {
			return nil
		}
		value, ok := parseSCIMJSONString(rawValue)
		if !ok {
			return newSCIMError(http.StatusBadRequest, "invalidValue", "name.formatted must be a string")
		}
		if strings.TrimSpace(value) != "" {
			state.DisplayName = strings.TrimSpace(value)
		}
	case "emails", "emails.value":
		if op == "remove" {
			return nil
		}
		email, ok := extractSCIMEmailFromJSON(rawValue)
		if !ok {
			return newSCIMError(http.StatusBadRequest, "invalidValue", "emails value must be a string or email array")
		}
		if email != "" {
			state.Email = email
		}
	default:
		// Optional profile or enterprise extension attributes (e.g. title,
		// preferredLanguage, enterprise:2.0:User:department) are accepted as no-ops
		// for Entra ID / Okta compatibility.
		return nil
	}
	return nil
}

func applySCIMGroupPatchOps(current models.SCIMGroup, currentMembers []string, ops []SCIMPatchOp) (string, string, []string, error) {
	displayName := current.DisplayName
	externalID := current.ExternalID
	memberSet := make(map[string]struct{}, len(currentMembers))
	for _, id := range currentMembers {
		memberSet[id] = struct{}{}
	}
	for _, operation := range ops {
		op := strings.ToLower(strings.TrimSpace(operation.Op))
		if op != "add" && op != "replace" && op != "remove" {
			return "", "", nil, newSCIMError(http.StatusBadRequest, "invalidSyntax", fmt.Sprintf("unsupported patch op %q", operation.Op))
		}
		rawPath := strings.TrimSpace(operation.Path)
		if rawPath == "" {
			if op == "remove" {
				return "", "", nil, newSCIMError(http.StatusBadRequest, "noTarget", "remove operation requires a path")
			}
			var payload map[string]json.RawMessage
			if err := json.Unmarshal(operation.Value, &payload); err != nil {
				return "", "", nil, newSCIMError(http.StatusBadRequest, "invalidSyntax", "pathless patch value must be a JSON object")
			}
			keys := sortedMapKeys(payload)
			for _, key := range keys {
				if err := applySCIMGroupFieldPatch(&displayName, &externalID, memberSet, op, key, payload[key]); err != nil {
					return "", "", nil, err
				}
			}
			continue
		}
		if err := applySCIMGroupFieldPatch(&displayName, &externalID, memberSet, op, rawPath, operation.Value); err != nil {
			return "", "", nil, err
		}
	}
	members := make([]string, 0, len(memberSet))
	for id := range memberSet {
		members = append(members, id)
	}
	sort.Strings(members)
	return displayName, externalID, members, nil
}

func applySCIMGroupFieldPatch(displayName, externalID *string, memberSet map[string]struct{}, op, rawPath string, rawValue json.RawMessage) error {
	trimmedPath := stripSCIMSchemaPrefix(strings.TrimSpace(rawPath))
	if matches := scimMemberValuePathPattern.FindStringSubmatch(trimmedPath); len(matches) == 3 {
		targetID := strings.TrimSpace(firstNonEmpty(matches[1], matches[2]))
		if targetID == "" {
			return newSCIMError(http.StatusBadRequest, "invalidPath", "member valuePath must specify a user id")
		}
		switch op {
		case "remove":
			delete(memberSet, targetID)
			return nil
		case "add", "replace":
			memberSet[targetID] = struct{}{}
			return nil
		}
	}
	switch strings.ToLower(trimmedPath) {
	case "displayname":
		if op == "remove" {
			return newSCIMError(http.StatusBadRequest, "mutability", "displayName cannot be removed")
		}
		value, ok := parseSCIMJSONString(rawValue)
		if !ok || strings.TrimSpace(value) == "" {
			return newSCIMError(http.StatusBadRequest, "invalidValue", "displayName must be a non-empty string")
		}
		*displayName = strings.TrimSpace(value)
	case "externalid":
		if op == "remove" {
			*externalID = ""
			return nil
		}
		value, ok := parseSCIMJSONString(rawValue)
		if !ok {
			return newSCIMError(http.StatusBadRequest, "invalidValue", "externalId must be a string")
		}
		*externalID = strings.TrimSpace(value)
	case "members":
		switch op {
		case "add":
			ids, err := extractSCIMMemberIDsFromJSON(rawValue)
			if err != nil {
				return err
			}
			for _, id := range ids {
				memberSet[id] = struct{}{}
			}
		case "replace":
			clear(memberSet)
			if len(strings.TrimSpace(string(rawValue))) == 0 || strings.TrimSpace(string(rawValue)) == "null" {
				return nil
			}
			ids, err := extractSCIMMemberIDsFromJSON(rawValue)
			if err != nil {
				return err
			}
			for _, id := range ids {
				memberSet[id] = struct{}{}
			}
		case "remove":
			if len(strings.TrimSpace(string(rawValue))) == 0 || strings.TrimSpace(string(rawValue)) == "null" {
				clear(memberSet)
				return nil
			}
			ids, err := extractSCIMMemberIDsFromJSON(rawValue)
			if err != nil {
				return err
			}
			for _, id := range ids {
				delete(memberSet, id)
			}
		}
	default:
		return nil
	}
	return nil
}
