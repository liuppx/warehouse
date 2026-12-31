package s3

import (
	"context"
	"encoding/xml"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/yeying-community/warehouse/internal/application/service"
	"github.com/yeying-community/warehouse/internal/domain/s3credential"
	"github.com/yeying-community/warehouse/internal/domain/user"
	"github.com/yeying-community/warehouse/internal/infrastructure/config"
)

func TestAuthenticateAcceptsPresignedURL(t *testing.T) {
	request := newPresignedGetRequest(t, time.Now().UTC(), 600)
	credential := s3credential.Credential{
		AccessKeyID: testAccessKey,
		Secret:      testSecretKey,
		OwnerUserID: "project",
		RootPath:    "/services/project",
		Permissions: "read",
		Status:      s3credential.StatusActive,
	}
	server := NewServer(config.S3Config{Region: "us-east-1"}, NewStaticCredentialResolver(credential), nil, nil, nil, nil)

	got, err := server.authenticate(request)
	if err != nil {
		t.Fatalf("authenticate presigned URL: %v", err)
	}
	if got.AccessKeyID != testAccessKey {
		t.Fatalf("unexpected credential: %q", got.AccessKeyID)
	}
}

type disabledCredentialOwner struct {
	user.Repository
}

func (disabledCredentialOwner) FindByID(ctx context.Context, id string) (*user.User, error) {
	return &user.User{ID: id, AccountStatus: user.AccountDisabled}, nil
}

func TestDisabledAccountRejectsExistingPresignedURL(t *testing.T) {
	req := newPresignedGetRequest(t, time.Now().UTC(), 600)
	credential := s3credential.Credential{
		AccessKeyID: testAccessKey, Secret: testSecretKey, OwnerUserID: "project", RootPath: "/services/project", Permissions: "read", Status: s3credential.StatusActive,
	}
	server := NewServer(config.S3Config{Region: "us-east-1"}, NewStaticCredentialResolver(credential), nil, disabledCredentialOwner{}, nil, nil)
	w := httptest.NewRecorder()
	server.ServeObjectRequest(w, req)
	if w.Code != 403 || !strings.Contains(w.Body.String(), "credential owner unavailable") {
		t.Fatalf("expected disabled owner rejection, got %d %s", w.Code, w.Body.String())
	}
}

func TestVisibleS3BucketsFollowsCredentialRootPath(t *testing.T) {
	tests := []struct {
		name     string
		rootPath string
		want     []string
	}{
		{name: "root", rootPath: "/", want: []string{"personal", "apps", "services"}},
		{name: "personal bucket", rootPath: "/personal", want: []string{"personal"}},
		{name: "personal prefix", rootPath: "/personal/docs", want: []string{"personal"}},
		{name: "apps bucket", rootPath: "/apps", want: []string{"apps"}},
		{name: "apps prefix", rootPath: "/apps/demo", want: []string{"apps"}},
		{name: "services bucket", rootPath: "/services", want: []string{"services"}},
		{name: "services prefix", rootPath: "/services/reports", want: []string{"services"}},
		{name: "invalid", rootPath: "/other", want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := visibleS3Buckets(tt.rootPath); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("visibleS3Buckets(%q) = %#v, want %#v", tt.rootPath, got, tt.want)
			}
		})
	}
}

func TestScopedListPrefix(t *testing.T) {
	tests := []struct {
		name      string
		rootPath  string
		bucket    string
		requested string
		want      string
		allowed   bool
	}{
		{name: "bucket root", rootPath: "/services/project", bucket: "services", want: "project", allowed: true},
		{name: "bound prefix", rootPath: "/services/project", bucket: "services", requested: "project", want: "project", allowed: true},
		{name: "bound child", rootPath: "/services/project", bucket: "services", requested: "project/releases", want: "project/releases", allowed: true},
		{name: "bound ancestor", rootPath: "/services/project/releases", bucket: "services", requested: "project", want: "project/releases", allowed: true},
		{name: "other prefix", rootPath: "/services/project", bucket: "services", requested: "private", allowed: false},
		{name: "other bucket", rootPath: "/services/project", bucket: "apps", requested: "project", allowed: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, allowed := scopedListPrefix(tt.rootPath, tt.bucket, tt.requested)
			if got != tt.want || allowed != tt.allowed {
				t.Fatalf("scopedListPrefix() = %q, %v; want %q, %v", got, allowed, tt.want, tt.allowed)
			}
		})
	}
}

func TestHandleDeleteObjectsDeletesRequestedKeys(t *testing.T) {
	root := t.TempDir()
	objects := service.NewObjectService(root)
	owner := user.NewUser("alice", "alice")
	if _, err := objects.PutForUser(t.Context(), owner, "personal", "docs/report.txt", strings.NewReader("hello")); err != nil {
		t.Fatalf("put object: %v", err)
	}

	server := &Server{objects: objects}
	credential := &s3credential.Credential{
		OwnerUserID: owner.ID,
		RootPath:    "/personal",
		Permissions: "delete",
	}
	req := httptest.NewRequest("POST", "/personal/?delete=", strings.NewReader(`<Delete><Object><Key>docs/report.txt</Key></Object></Delete>`))
	resp := httptest.NewRecorder()

	server.handleDeleteObjects(resp, req, credential, owner, "personal", "")

	if resp.Code != 200 {
		t.Fatalf("status = %d, want 200", resp.Code)
	}
	if _, err := objects.Stat(t.Context(), owner.Directory, "personal", "docs/report.txt"); err == nil {
		t.Fatal("expected object to be deleted")
	}
	var result deleteObjectsResult
	if err := xml.Unmarshal(resp.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(result.Deleted) != 1 || result.Deleted[0].Key != "docs/report.txt" {
		t.Fatalf("unexpected deleted response: %+v", result)
	}
	if len(result.Errors) != 0 {
		t.Fatalf("unexpected errors: %+v", result.Errors)
	}
}

func TestHandleDeleteObjectsEnforcesCredentialScopePerKey(t *testing.T) {
	root := t.TempDir()
	objects := service.NewObjectService(root)
	owner := user.NewUser("alice", "alice")
	for _, key := range []string{"project/allowed.txt", "private/denied.txt"} {
		if _, err := objects.PutForUser(t.Context(), owner, "services", key, strings.NewReader(key)); err != nil {
			t.Fatalf("put %s: %v", key, err)
		}
	}

	server := &Server{objects: objects}
	credential := &s3credential.Credential{
		OwnerUserID: owner.ID,
		RootPath:    "/services/project",
		Permissions: "delete",
	}
	req := httptest.NewRequest("POST", "/services/?delete=", strings.NewReader(`<Delete><Object><Key>project/allowed.txt</Key></Object><Object><Key>private/denied.txt</Key></Object></Delete>`))
	resp := httptest.NewRecorder()

	server.handleDeleteObjects(resp, req, credential, owner, "services", "")

	if resp.Code != 200 {
		t.Fatalf("status = %d, want 200", resp.Code)
	}
	if _, err := objects.Stat(t.Context(), owner.Directory, "services", "project/allowed.txt"); err == nil {
		t.Fatal("expected scoped object to be deleted")
	}
	if _, err := objects.Stat(t.Context(), owner.Directory, "services", "private/denied.txt"); err != nil {
		t.Fatalf("expected out-of-scope object to remain: %v", err)
	}
	var result deleteObjectsResult
	if err := xml.Unmarshal(resp.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(result.Deleted) != 1 || result.Deleted[0].Key != "project/allowed.txt" {
		t.Fatalf("unexpected deleted response: %+v", result.Deleted)
	}
	if len(result.Errors) != 1 || result.Errors[0].Key != "private/denied.txt" || result.Errors[0].Code != "AccessDenied" {
		t.Fatalf("unexpected error response: %+v", result.Errors)
	}
}
