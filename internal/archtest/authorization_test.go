package archtest

import "testing"

func TestRepositoryAuthorizationUsesResourceSeam(t *testing.T) {
	files, err := LoadTenancyFiles("../..", "internal", "cmd")
	if err != nil {
		t.Fatalf("load repository files: %v", err)
	}
	for _, violation := range CheckAuthorization(files) {
		t.Error(violation)
	}
}

func TestCheckAuthorizationDetectsBypasses(t *testing.T) {
	cases := []struct {
		name   string
		path   string
		source string
		want   int
	}{
		{
			name:   "legacy knowledge-base helper",
			source: "package sample\nfunc f() { s.authz.AuthorizeKnowledgeBase(ctx, principal, id, action) }\n",
			want:   1,
		},
		{
			name:   "generic object check in a domain package",
			source: "package sample\nfunc f() { s.authz.Authorize(ctx, principal, action, object) }\n",
			want:   1,
		},
		{
			name:   "multiline selector call cannot bypass AST scan",
			source: "package sample\nfunc f() {\n\ts.authz.\n\t\tAuthorize(ctx, principal, action, object)\n}\n",
			want:   1,
		},
		{
			name:   "inline leading block comment cannot bypass AST scan",
			source: "package sample\nfunc f() { /* bypass */ s.authz.Authorize(ctx, principal, action, object) }\n",
			want:   1,
		},
		{
			name:   "parenthesized call cannot bypass AST scan",
			source: "package sample\nfunc f() { (s.authz.Authorize)(ctx, principal, action, object); (resourcePath)(id) }\n",
			want:   2,
		},
		{
			name:   "method-value capture cannot bypass AST scan",
			source: "package sample\nfunc f() { fn := s.authz.Authorize; _ = fn }\n",
			want:   1,
		},
		{
			name:   "hand-built policy path",
			source: "package sample\nfunc f() { path := resourcePath(id); _ = path }\n",
			want:   1,
		},
		{
			name:   "parse error is reported fail-closed",
			source: "package sample\nfunc broken( {\n",
			want:   1,
		},
		{
			name:   "authz package itself is exempt",
			path:   "internal/authz/service.go",
			source: "package authz\nfunc f() { s.Authorize(ctx, principal, action, object) }\n",
			want:   0,
		},
		{
			name:   "resource seam",
			source: "package sample\nfunc f() { s.authz.AuthorizeResource(ctx, principal, authz.ResourceTarget{KnowledgeBaseID: id}, action) }\n",
		},
		{
			name:   "collection check stays allowed",
			source: "package sample\nfunc f() { s.authz.AuthorizeKnowledgeBases(ctx, principal, \"write\") }\n",
		},
		{
			name:   "scope and filter helpers stay allowed",
			source: "package sample\nfunc f() { s.authz.FilterReadable(ctx, scope, refs) }\n",
		},
		{
			name:   "comments and string literals are ignored",
			source: "package sample\n// use AuthorizeResource instead of .Authorize( here\nconst doc = \"do not call .Authorize( directly\"\n",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			filePath := testCase.path
			if filePath == "" {
				filePath = "internal/sample/service.go"
			}
			files := []TenancyFile{{Path: filePath, Source: []byte(testCase.source)}}
			if got := len(CheckAuthorization(files)); got != testCase.want {
				t.Fatalf("got %d violations, want %d", got, testCase.want)
			}
		})
	}
}
