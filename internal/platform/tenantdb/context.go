package tenantdb

import "context"

type tenantKey struct{}
type txTenantKey struct{}

// WithTenant carries the tenant through async work (queued tasks, maintenance
// loops) that no longer has the HTTP request context.
func WithTenant(ctx context.Context, tenantID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, tenantKey{}, tenantID)
}

// TenantFrom returns the tenant carried by the context.
func TenantFrom(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	tenantID, ok := ctx.Value(tenantKey{}).(string)
	return tenantID, ok && tenantID != ""
}

// WithTxTenant records which tenant has already had app.tenant_id applied on
// the active transaction so nested Scoped helpers skip redundant set_config RPCs.
func WithTxTenant(ctx context.Context, tenantID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, txTenantKey{}, tenantID)
}

// TxTenantFrom returns the tenant ID bound to the active transaction, if any.
func TxTenantFrom(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	tenantID, _ := ctx.Value(txTenantKey{}).(string)
	return tenantID
}
