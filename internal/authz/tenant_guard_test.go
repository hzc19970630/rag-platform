package authz

import (
	"context"
	"errors"
	"testing"

	"github.com/hzc19970630/rag-platform/internal/apperror"
)

func TestCheckTenantAdminSession(t *testing.T) {
	_, db := newAuthzFixture(t)
	ctx := context.Background()

	tests := []struct {
		name         string
		db           bool
		principal    Principal
		allowedRoles []string
		wantRole     string
		wantErr      error
	}{
		{
			name:      "missing tenant",
			db:        true,
			principal: Principal{SubjectID: "owner-a"},
			wantErr:   apperror.ErrUnauthenticated,
		},
		{
			name:      "missing subject",
			db:        true,
			principal: Principal{TenantID: "tenant-a"},
			wantErr:   apperror.ErrUnauthenticated,
		},
		{
			name: "api key rejected",
			db:   true,
			principal: Principal{
				TenantID:       "tenant-a",
				SubjectID:      "owner-a",
				CredentialType: "api_key",
			},
			wantErr: apperror.ErrForbidden,
		},
		{
			name:      "nil db fails closed",
			db:        false,
			principal: Principal{TenantID: "tenant-a", SubjectID: "owner-a"},
			wantErr:   apperror.ErrForbidden,
		},
		{
			name:      "unknown member rejected",
			db:        true,
			principal: Principal{TenantID: "tenant-a", SubjectID: "ghost"},
			wantErr:   apperror.ErrForbidden,
		},
		{
			name:      "viewer rejected for default admin roles",
			db:        true,
			principal: Principal{TenantID: "tenant-a", SubjectID: "viewer-a"},
			wantErr:   apperror.ErrForbidden,
		},
		{
			name:      "admin allowed for default roles",
			db:        true,
			principal: Principal{TenantID: "tenant-a", SubjectID: "admin-a"},
			wantRole:  "admin",
		},
		{
			name:         "admin rejected for owner-only check",
			db:           true,
			principal:    Principal{TenantID: "tenant-a", SubjectID: "admin-a"},
			allowedRoles: []string{"owner"},
			wantErr:      apperror.ErrForbidden,
		},
		{
			name:         "owner allowed for owner-only check",
			db:           true,
			principal:    Principal{TenantID: "tenant-a", SubjectID: "owner-a"},
			allowedRoles: []string{"owner"},
			wantRole:     "owner",
		},
		{
			name:      "cross-tenant isolation denies owner-b in tenant-a",
			db:        true,
			principal: Principal{TenantID: "tenant-a", SubjectID: "owner-b"},
			wantErr:   apperror.ErrForbidden,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			targetDB := db
			if !tc.db {
				targetDB = nil
			}
			role, err := CheckTenantAdminSession(ctx, targetDB, tc.principal, tc.allowedRoles...)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("CheckTenantAdminSession = (%q, %v), want err %v", role, err, tc.wantErr)
				}
				return
			}
			if err != nil || role != tc.wantRole {
				t.Fatalf("CheckTenantAdminSession = (%q, %v), want (%q, nil)", role, err, tc.wantRole)
			}
		})
	}
}
