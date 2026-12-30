package views

import (
	"github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/datasource"
)

func Connector(view datasource.ConnectorView) httpapi.Connector {
	return httpapi.Connector{
		ID:                  view.ID,
		TenantID:            view.TenantID,
		KnowledgeBaseID:     view.KnowledgeBaseID,
		Name:                view.Name,
		Type:                view.Type,
		Config:              ConnectorConfig(view.Config),
		Enabled:             view.Enabled,
		SyncIntervalSeconds: view.SyncIntervalSeconds,
		NextSyncAt:          view.NextSyncAt,
		LastSyncAt:          view.LastSyncAt,
		HasCredential:       view.HasCredential,
		CreatedBy:           view.CreatedBy,
		CreatedAt:           view.CreatedAt,
		UpdatedAt:           view.UpdatedAt,
	}
}

func Connectors(rows []datasource.ConnectorView) []httpapi.Connector {
	items := make([]httpapi.Connector, 0, len(rows))
	for _, row := range rows {
		items = append(items, Connector(row))
	}
	return items
}

func ConnectorConfig(view datasource.ConnectorConfig) httpapi.ConnectorConfig {
	out := httpapi.ConnectorConfig{
		ManifestURL:       view.ManifestURL,
		RequestsPerSecond: view.RequestsPerSecond,
		MaxItemsPerRun:    view.MaxItemsPerRun,
		ACLMode:           view.ACLMode,
		ACLMapping:        aclMappingView(view.ACLMapping),
		TargetFolderID:    view.TargetFolderID,
		TargetTagNames:    cloneStrings(view.TargetTagNames),
		PluginConfig:      cloneAnyMap(view.PluginConfig),
	}
	if view.S3 != nil {
		out.S3 = &httpapi.S3ConnectorConfig{
			Endpoint:             view.S3.Endpoint,
			Bucket:               view.S3.Bucket,
			Prefix:               view.S3.Prefix,
			Region:               view.S3.Region,
			UseTLS:               view.S3.UseTLS,
			ForcePathStyle:       view.S3.ForcePathStyle,
			IncludeExtensions:    append([]string(nil), view.S3.IncludeExtensions...),
			ExcludePrefixes:      append([]string(nil), view.S3.ExcludePrefixes...),
			SkipUnsupportedFiles: view.S3.SkipUnsupportedFiles,
		}
	}
	if view.EnterpriseDMS != nil {
		out.EnterpriseDMS = &httpapi.EnterpriseDMSConfig{
			Preset:              view.EnterpriseDMS.Preset,
			BaseURL:             view.EnterpriseDMS.BaseURL,
			ListPath:            view.EnterpriseDMS.ListPath,
			DownloadURLTemplate: view.EnterpriseDMS.DownloadURLTemplate,
			PaginationMode:      view.EnterpriseDMS.PaginationMode,
			PageSize:            view.EnterpriseDMS.PageSize,
			MaxPages:            view.EnterpriseDMS.MaxPages,
			PageParam:           view.EnterpriseDMS.PageParam,
			PageSizeParam:       view.EnterpriseDMS.PageSizeParam,
			CursorParam:         view.EnterpriseDMS.CursorParam,
			OffsetParam:         view.EnterpriseDMS.OffsetParam,
			ExtraHeaders:        cloneStringMap(view.EnterpriseDMS.ExtraHeaders),
			FieldMap: httpapi.DMSFieldMap{
				ItemsPath:           view.EnterpriseDMS.FieldMap.ItemsPath,
				IDField:             view.EnterpriseDMS.FieldMap.IDField,
				NameField:           view.EnterpriseDMS.FieldMap.NameField,
				PathField:           view.EnterpriseDMS.FieldMap.PathField,
				VersionField:        view.EnterpriseDMS.FieldMap.VersionField,
				ChecksumField:       view.EnterpriseDMS.FieldMap.ChecksumField,
				DownloadURLField:    view.EnterpriseDMS.FieldMap.DownloadURLField,
				DeletedField:        view.EnterpriseDMS.FieldMap.DeletedField,
				NextCursorField:     view.EnterpriseDMS.FieldMap.NextCursorField,
				HasMoreField:        view.EnterpriseDMS.FieldMap.HasMoreField,
				ACLGroupsField:      view.EnterpriseDMS.FieldMap.ACLGroupsField,
				ACLDepartmentsField: view.EnterpriseDMS.FieldMap.ACLDepartmentsField,
				ACLUsersField:       view.EnterpriseDMS.FieldMap.ACLUsersField,
				ACLPrincipalsField:  view.EnterpriseDMS.FieldMap.ACLPrincipalsField,
			},
			SkipUnsupportedFiles: view.EnterpriseDMS.SkipUnsupportedFiles,
		}
	}
	if view.WebDAV != nil {
		out.WebDAV = &httpapi.WebDAVConfig{
			BaseURL:              view.WebDAV.BaseURL,
			RootPath:             view.WebDAV.RootPath,
			MaxDepth:             view.WebDAV.MaxDepth,
			IncludeExtensions:    append([]string(nil), view.WebDAV.IncludeExtensions...),
			ExcludePrefixes:      append([]string(nil), view.WebDAV.ExcludePrefixes...),
			SkipUnsupportedFiles: view.WebDAV.SkipUnsupportedFiles,
		}
	}
	return out
}

func ConnectorTestResult(view datasource.TestResult) httpapi.ConnectorTestResult {
	return httpapi.ConnectorTestResult{
		OK:          view.OK,
		Message:     view.Message,
		SampleCount: view.SampleCount,
		LatencyMS:   view.LatencyMS,
		CheckedAt:   view.CheckedAt,
	}
}

func ConnectorRun(view datasource.RunView) httpapi.ConnectorRun {
	return httpapi.ConnectorRun{
		ID:              view.ID,
		TenantID:        view.TenantID,
		ConnectorID:     view.ConnectorID,
		KnowledgeBaseID: view.KnowledgeBaseID,
		Mode:            view.Mode,
		Status:          view.Status,
		Cursor:          view.Cursor,
		ResumeOfRunID:   view.ResumeOfRunID,
		TriggeredBy:     view.TriggeredBy,
		ItemsTotal:      view.ItemsTotal,
		ItemsCreated:    view.ItemsCreated,
		ItemsUpdated:    view.ItemsUpdated,
		ItemsDeleted:    view.ItemsDeleted,
		ItemsSkipped:    view.ItemsSkipped,
		ItemsFailed:     view.ItemsFailed,
		ErrorSummary:    view.ErrorSummary,
		CancelRequested: view.CancelRequested,
		Attempts:        view.Attempts,
		StartedAt:       view.StartedAt,
		FinishedAt:      view.FinishedAt,
		CreatedAt:       view.CreatedAt,
	}
}

func ConnectorRuns(rows []datasource.RunView) []httpapi.ConnectorRun {
	items := make([]httpapi.ConnectorRun, 0, len(rows))
	for _, row := range rows {
		items = append(items, ConnectorRun(row))
	}
	return items
}

func ConnectorTypes(rows []datasource.ConnectorDescriptor) []httpapi.ConnectorTypeInfo {
	items := make([]httpapi.ConnectorTypeInfo, 0, len(rows))
	for _, row := range rows {
		items = append(items, httpapi.ConnectorTypeInfo{
			Type:                     row.Type,
			DisplayName:              row.DisplayName,
			Description:              row.Description,
			Builtin:                  row.Builtin,
			SupportedCredentialTypes: cloneStrings(row.SupportedCredentialTypes),
			SupportsSourceACL:        row.SupportsSourceACL,
		})
	}
	return items
}

func ConnectorPermissions(view datasource.PermissionMappingView) httpapi.ConnectorPermissions {
	members := make([]httpapi.PermissionMember, 0, len(view.Members))
	for _, member := range view.Members {
		members = append(members, httpapi.PermissionMember{UserID: member.UserID, Role: member.Role})
	}
	out := httpapi.ConnectorPermissions{
		ConnectorID:     view.ConnectorID,
		KnowledgeBaseID: view.KnowledgeBaseID,
		SourceACL:       view.SourceACL,
		EffectiveACL:    view.EffectiveACL,
		ACLMode:         view.ACLMode,
		ACLVersion:      view.ACLVersion,
		TargetFolderID:  view.TargetFolderID,
		Members:         members,
		UnmappedKeys:    cloneStrings(view.UnmappedKeys),
	}
	if len(view.ManagedFolderGrants) > 0 {
		grants := make([]httpapi.ManagedFolderGrant, 0, len(view.ManagedFolderGrants))
		for _, g := range view.ManagedFolderGrants {
			grants = append(grants, httpapi.ManagedFolderGrant{
				FolderID:      g.FolderID,
				PrincipalType: g.PrincipalType,
				PrincipalID:   g.PrincipalID,
				PrincipalName: g.PrincipalName,
				Role:          g.Role,
				ExternalKey:   g.ExternalKey,
			})
		}
		out.ManagedFolderGrants = grants
	}
	if view.ItemACLSummary != nil {
		out.ItemACLSummary = &httpapi.ItemACLSummary{
			EnforcedDocuments:  view.ItemACLSummary.EnforcedDocuments,
			TotalGrants:        view.ItemACLSummary.TotalGrants,
			UnmappedDocuments:  view.ItemACLSummary.UnmappedDocuments,
			DistinctPrincipals: view.ItemACLSummary.DistinctPrincipals,
		}
	}
	return out
}

func CreateConnectorInput(input httpapi.ConnectorCreateRequest) datasource.CreateConnectorInput {
	return datasource.CreateConnectorInput{
		Name:                input.Name,
		Type:                input.Type,
		Config:              connectorConfig(input.Config),
		Credential:          credential(input.Credential),
		SyncIntervalSeconds: input.SyncIntervalSeconds,
		Enabled:             input.Enabled,
	}
}

func UpdateConnectorInput(input httpapi.ConnectorUpdateRequest) datasource.UpdateConnectorInput {
	result := datasource.UpdateConnectorInput{
		Name:                input.Name,
		Credential:          credential(input.Credential),
		SyncIntervalSeconds: input.SyncIntervalSeconds,
		Enabled:             input.Enabled,
	}
	if input.Config != nil {
		config := connectorConfig(*input.Config)
		result.Config = &config
	}
	return result
}

func connectorConfig(view httpapi.ConnectorConfig) datasource.ConnectorConfig {
	out := datasource.ConnectorConfig{
		ManifestURL:       view.ManifestURL,
		RequestsPerSecond: view.RequestsPerSecond,
		MaxItemsPerRun:    view.MaxItemsPerRun,
		ACLMode:           view.ACLMode,
		ACLMapping:        aclMappingInput(view.ACLMapping),
		TargetFolderID:    view.TargetFolderID,
		TargetTagNames:    cloneStrings(view.TargetTagNames),
		PluginConfig:      cloneAnyMap(view.PluginConfig),
	}
	if view.S3 != nil {
		out.S3 = &datasource.S3ConnectorConfig{
			Endpoint:             view.S3.Endpoint,
			Bucket:               view.S3.Bucket,
			Prefix:               view.S3.Prefix,
			Region:               view.S3.Region,
			UseTLS:               view.S3.UseTLS,
			ForcePathStyle:       view.S3.ForcePathStyle,
			IncludeExtensions:    append([]string(nil), view.S3.IncludeExtensions...),
			ExcludePrefixes:      append([]string(nil), view.S3.ExcludePrefixes...),
			SkipUnsupportedFiles: view.S3.SkipUnsupportedFiles,
		}
	}
	if view.EnterpriseDMS != nil {
		out.EnterpriseDMS = &datasource.EnterpriseDMSConfig{
			Preset:              view.EnterpriseDMS.Preset,
			BaseURL:             view.EnterpriseDMS.BaseURL,
			ListPath:            view.EnterpriseDMS.ListPath,
			DownloadURLTemplate: view.EnterpriseDMS.DownloadURLTemplate,
			PaginationMode:      view.EnterpriseDMS.PaginationMode,
			PageSize:            view.EnterpriseDMS.PageSize,
			MaxPages:            view.EnterpriseDMS.MaxPages,
			PageParam:           view.EnterpriseDMS.PageParam,
			PageSizeParam:       view.EnterpriseDMS.PageSizeParam,
			CursorParam:         view.EnterpriseDMS.CursorParam,
			OffsetParam:         view.EnterpriseDMS.OffsetParam,
			ExtraHeaders:        cloneStringMap(view.EnterpriseDMS.ExtraHeaders),
			FieldMap: datasource.DMSFieldMap{
				ItemsPath:           view.EnterpriseDMS.FieldMap.ItemsPath,
				IDField:             view.EnterpriseDMS.FieldMap.IDField,
				NameField:           view.EnterpriseDMS.FieldMap.NameField,
				PathField:           view.EnterpriseDMS.FieldMap.PathField,
				VersionField:        view.EnterpriseDMS.FieldMap.VersionField,
				ChecksumField:       view.EnterpriseDMS.FieldMap.ChecksumField,
				DownloadURLField:    view.EnterpriseDMS.FieldMap.DownloadURLField,
				DeletedField:        view.EnterpriseDMS.FieldMap.DeletedField,
				NextCursorField:     view.EnterpriseDMS.FieldMap.NextCursorField,
				HasMoreField:        view.EnterpriseDMS.FieldMap.HasMoreField,
				ACLGroupsField:      view.EnterpriseDMS.FieldMap.ACLGroupsField,
				ACLDepartmentsField: view.EnterpriseDMS.FieldMap.ACLDepartmentsField,
				ACLUsersField:       view.EnterpriseDMS.FieldMap.ACLUsersField,
				ACLPrincipalsField:  view.EnterpriseDMS.FieldMap.ACLPrincipalsField,
			},
			SkipUnsupportedFiles: view.EnterpriseDMS.SkipUnsupportedFiles,
		}
	}
	if view.WebDAV != nil {
		out.WebDAV = &datasource.WebDAVConfig{
			BaseURL:              view.WebDAV.BaseURL,
			RootPath:             view.WebDAV.RootPath,
			MaxDepth:             view.WebDAV.MaxDepth,
			IncludeExtensions:    append([]string(nil), view.WebDAV.IncludeExtensions...),
			ExcludePrefixes:      append([]string(nil), view.WebDAV.ExcludePrefixes...),
			SkipUnsupportedFiles: view.WebDAV.SkipUnsupportedFiles,
		}
	}
	return out
}

func credential(view *httpapi.CredentialInput) *datasource.CredentialInput {
	if view == nil {
		return nil
	}
	return &datasource.CredentialInput{
		Type:         view.Type,
		Token:        view.Token,
		Username:     view.Username,
		Password:     view.Password,
		HeaderName:   view.HeaderName,
		AccessKey:    view.AccessKey,
		SecretKey:    view.SecretKey,
		SessionToken: view.SessionToken,
	}
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneAnyMap(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func aclMappingView(in *datasource.ACLMappingConfig) *httpapi.ACLMappingConfig {
	if in == nil {
		return nil
	}
	out := &httpapi.ACLMappingConfig{
		DefaultRole:           in.DefaultRole,
		AutoMatchExternalKeys: in.AutoMatchExternalKeys,
		AllowEmailAutoMatch:   in.AllowEmailAutoMatch,
		FallbackToDefaultACL:  in.FallbackToDefaultACL,
	}
	if len(in.Rules) > 0 {
		out.Rules = make([]httpapi.ExternalACLRule, 0, len(in.Rules))
		for _, r := range in.Rules {
			out.Rules = append(out.Rules, httpapi.ExternalACLRule{
				ExternalKey:   r.ExternalKey,
				PrincipalType: r.PrincipalType,
				PrincipalID:   r.PrincipalID,
				Role:          r.Role,
			})
		}
	}
	if len(in.PathRules) > 0 {
		out.PathRules = make([]httpapi.PathACLRule, 0, len(in.PathRules))
		for _, pr := range in.PathRules {
			item := httpapi.PathACLRule{
				PathPrefix:   pr.PathPrefix,
				ExternalKeys: cloneStrings(pr.ExternalKeys),
			}
			if len(pr.Principals) > 0 {
				item.Principals = make([]httpapi.SourceACLPrincipal, 0, len(pr.Principals))
				for _, p := range pr.Principals {
					item.Principals = append(item.Principals, httpapi.SourceACLPrincipal{Type: p.Type, ID: p.ID, Role: p.Role})
				}
			}
			out.PathRules = append(out.PathRules, item)
		}
	}
	return out
}

func aclMappingInput(in *httpapi.ACLMappingConfig) *datasource.ACLMappingConfig {
	if in == nil {
		return nil
	}
	out := &datasource.ACLMappingConfig{
		DefaultRole:           in.DefaultRole,
		AutoMatchExternalKeys: in.AutoMatchExternalKeys,
		AllowEmailAutoMatch:   in.AllowEmailAutoMatch,
		FallbackToDefaultACL:  in.FallbackToDefaultACL,
	}
	if len(in.Rules) > 0 {
		out.Rules = make([]datasource.ExternalACLRule, 0, len(in.Rules))
		for _, r := range in.Rules {
			out.Rules = append(out.Rules, datasource.ExternalACLRule{
				ExternalKey:   r.ExternalKey,
				PrincipalType: r.PrincipalType,
				PrincipalID:   r.PrincipalID,
				Role:          r.Role,
			})
		}
	}
	if len(in.PathRules) > 0 {
		out.PathRules = make([]datasource.PathACLRule, 0, len(in.PathRules))
		for _, pr := range in.PathRules {
			item := datasource.PathACLRule{
				PathPrefix:   pr.PathPrefix,
				ExternalKeys: cloneStrings(pr.ExternalKeys),
			}
			if len(pr.Principals) > 0 {
				item.Principals = make([]datasource.SourceACLPrincipal, 0, len(pr.Principals))
				for _, p := range pr.Principals {
					item.Principals = append(item.Principals, datasource.SourceACLPrincipal{Type: p.Type, ID: p.ID, Role: p.Role})
				}
			}
			out.PathRules = append(out.PathRules, item)
		}
	}
	return out
}
