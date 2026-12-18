/*
Copyright 2022 The Tekton Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package git

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	resolverconfig "github.com/tektoncd/pipeline/pkg/apis/config/resolver"
	pipelinev1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	"github.com/tektoncd/pipeline/pkg/apis/resolution/v1beta1"
	"github.com/tektoncd/pipeline/pkg/internal/resolution"
	"github.com/tektoncd/pipeline/pkg/internal/scmclient"
	ttesting "github.com/tektoncd/pipeline/pkg/reconciler/testing"
	"github.com/tektoncd/pipeline/pkg/resolution/common"
	"github.com/tektoncd/pipeline/pkg/resolution/resolver/framework"
	frtesting "github.com/tektoncd/pipeline/pkg/resolution/resolver/framework/testing"
	"github.com/tektoncd/pipeline/test"
	"github.com/tektoncd/pipeline/test/diff"
	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/cache"
	fakekubeclient "k8s.io/client-go/kubernetes/fake"
	"knative.dev/pkg/system"
	_ "knative.dev/pkg/system/testing"
)

func TestGetSelector(t *testing.T) {
	resolver := Resolver{}
	sel := resolver.GetSelector(t.Context())
	if typ, has := sel[common.LabelKeyResolverType]; !has {
		t.Fatalf("unexpected selector: %v", sel)
	} else if typ != labelValueGitResolverType {
		t.Fatalf("unexpected type: %q", typ)
	}
}

func TestValidateParams(t *testing.T) {
	tests := []struct {
		name    string
		wantErr string
		params  map[string]string
	}{
		{
			name: "params with revision",
			params: map[string]string{
				UrlParam:      "http://foo/bar/hello/moto",
				PathParam:     "bar",
				RevisionParam: "baz",
			},
		},
		{
			name: "https url",
			params: map[string]string{
				UrlParam:      "https://foo/bar/hello/moto",
				PathParam:     "bar",
				RevisionParam: "baz",
			},
		},
		{
			name: "https url with username password",
			params: map[string]string{
				UrlParam:      "https://user:pass@foo/bar/hello/moto",
				PathParam:     "bar",
				RevisionParam: "baz",
			},
		},
		{
			name: "git server url",
			params: map[string]string{
				UrlParam:      "git://repo/hello/moto",
				PathParam:     "bar",
				RevisionParam: "baz",
			},
		},
		{
			name: "git url from a local repository is rejected",
			params: map[string]string{
				UrlParam:      "/tmp/repo",
				PathParam:     "bar",
				RevisionParam: "baz",
			},
			wantErr: "invalid git repository url: /tmp/repo",
		},
		{
			name: "git url from a git ssh repository",
			params: map[string]string{
				UrlParam:      "git@host.com:foo/bar",
				PathParam:     "bar",
				RevisionParam: "baz",
			},
		},
		{
			name: "git url from an ssh:// repository",
			params: map[string]string{
				UrlParam:      "ssh://git@host.com/foo/bar",
				PathParam:     "bar",
				RevisionParam: "baz",
			},
		},
		{
			name: "git url from an ftp repository",
			params: map[string]string{
				UrlParam:      "ftp://host.com/foo/bar",
				PathParam:     "bar",
				RevisionParam: "baz",
			},
		},
		{
			name: "git url from an ftps repository",
			params: map[string]string{
				UrlParam:      "ftps://host.com/foo/bar",
				PathParam:     "bar",
				RevisionParam: "baz",
			},
		},
		{
			name: "leading slash is stripped",
			params: map[string]string{
				UrlParam:      "https://foo/bar/hello/moto",
				PathParam:     "/task/git-clone/0.10/git-clone.yaml",
				RevisionParam: "baz",
			},
		},
		{
			name: "bad url",
			params: map[string]string{
				UrlParam:      "foo://bar",
				PathParam:     "path",
				RevisionParam: "revision",
			},
			wantErr: "invalid git repository url: foo://bar",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resolver := Resolver{}
			err := resolver.ValidateParams(t.Context(), toParams(tt.params))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error validating params: %v", err)
				}
				return
			}

			if d := cmp.Diff(tt.wantErr, err.Error()); d != "" {
				t.Errorf("unexpected error: %s", diff.PrintWantGot(d))
			}
		})
	}
}

func TestValidateParamsNotEnabled(t *testing.T) {
	resolver := Resolver{}

	var err error

	someParams := map[string]string{
		PathParam:     "bar",
		RevisionParam: "baz",
	}
	err = resolver.ValidateParams(resolverDisabledContext(), toParams(someParams))
	if err == nil {
		t.Fatalf("expected disabled err")
	}
	if d := cmp.Diff(disabledError, err.Error()); d != "" {
		t.Errorf("unexpected error: %s", diff.PrintWantGot(d))
	}
}

func TestValidateParams_Failure(t *testing.T) {
	testCases := []struct {
		name        string
		params      map[string]string
		expectedErr string
	}{
		{
			name: "missing multiple",
			params: map[string]string{
				OrgParam:  "abcd1234",
				RepoParam: "foo",
			},
			expectedErr: fmt.Sprintf("missing required git resolver params: %s, %s", RevisionParam, PathParam),
		}, {
			name: "no repo or url",
			params: map[string]string{
				RevisionParam: "abcd1234",
				PathParam:     "/foo/bar",
			},
			expectedErr: "must specify one of 'url' or 'repo'",
		}, {
			name: "both repo and url",
			params: map[string]string{
				RevisionParam: "abcd1234",
				PathParam:     "/foo/bar",
				UrlParam:      "http://foo",
				RepoParam:     "foo",
			},
			expectedErr: "cannot specify both 'url' and 'repo'",
		}, {
			name: "no org with repo",
			params: map[string]string{
				RevisionParam: "abcd1234",
				PathParam:     "/foo/bar",
				RepoParam:     "foo",
			},
			expectedErr: "'org' is required when 'repo' is specified",
		}, {
			name: "revision starts with dash (argument injection)",
			params: map[string]string{
				RevisionParam: "--upload-pack=/bin/sh",
				PathParam:     "foo/bar.yaml",
				UrlParam:      "https://github.com/tektoncd/catalog",
			},
			expectedErr: `invalid revision "--upload-pack=/bin/sh": must not begin with '-'`,
		}, {
			name: "revision starts with single dash",
			params: map[string]string{
				RevisionParam: "-v",
				PathParam:     "foo/bar.yaml",
				UrlParam:      "https://github.com/tektoncd/catalog",
			},
			expectedErr: `invalid revision "-v": must not begin with '-'`,
		}, {
			name: "local filesystem url rejected",
			params: map[string]string{
				RevisionParam: "main",
				PathParam:     "foo/bar.yaml",
				UrlParam:      "/tmp/localrepo",
			},
			expectedErr: "invalid git repository url: /tmp/localrepo",
		}, {
			name: "file:// url rejected",
			params: map[string]string{
				RevisionParam: "main",
				PathParam:     "foo/bar.yaml",
				UrlParam:      "file:///tmp/localrepo",
			},
			expectedErr: "invalid git repository url: file:///tmp/localrepo",
		}, {
			name: "path traversal with dot-dot",
			params: map[string]string{
				RevisionParam: "abcd1234",
				PathParam:     "../../etc/passwd",
				UrlParam:      "https://github.com/tektoncd/catalog",
			},
			expectedErr: `invalid path "../../etc/passwd": must not contain '..' components`,
		}, {
			name: "path traversal deeply nested",
			params: map[string]string{
				RevisionParam: "abcd1234",
				PathParam:     "../../../../var/run/secrets/kubernetes.io/serviceaccount/token",
				UrlParam:      "https://github.com/tektoncd/catalog",
			},
			expectedErr: `invalid path "../../../../var/run/secrets/kubernetes.io/serviceaccount/token": must not contain '..' components`,
		}, {
			name: "path traversal with leading dot-dot",
			params: map[string]string{
				RevisionParam: "abcd1234",
				PathParam:     "../secret",
				UrlParam:      "https://github.com/tektoncd/catalog",
			},
			expectedErr: `invalid path "../secret": must not contain '..' components`,
		}, {
			name: "path traversal embedded dot-dot",
			params: map[string]string{
				RevisionParam: "abcd1234",
				PathParam:     "foo/../../../etc/passwd",
				UrlParam:      "https://github.com/tektoncd/catalog",
			},
			expectedErr: `invalid path "foo/../../../etc/passwd": must not contain '..' components`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			resolver := &Resolver{}
			err := resolver.ValidateParams(t.Context(), toParams(tc.params))
			if err == nil {
				t.Fatalf("got no error, but expected: %s", tc.expectedErr)
			}
			if d := cmp.Diff(tc.expectedErr, err.Error()); d != "" {
				t.Errorf("error did not match: %s", diff.PrintWantGot(d))
			}
		})
	}
}

func TestGetResolutionTimeoutDefault(t *testing.T) {
	resolver := Resolver{}
	defaultTimeout := 30 * time.Minute
	timeout, err := resolver.GetResolutionTimeout(t.Context(), defaultTimeout, map[string]string{})
	if err != nil {
		t.Fatalf("couldn't get default-timeout: %v", err)
	}
	if timeout != defaultTimeout {
		t.Fatalf("expected default timeout to be returned")
	}
}

func TestGetResolutionTimeoutCustom(t *testing.T) {
	resolver := Resolver{}
	defaultTimeout := 30 * time.Minute
	configTimeout := 5 * time.Second
	config := map[string]string{
		DefaultTimeoutKey: configTimeout.String(),
	}
	ctx := framework.InjectResolverConfigToContext(t.Context(), config)
	timeout, err := resolver.GetResolutionTimeout(ctx, defaultTimeout, map[string]string{})
	if err != nil {
		t.Fatalf("couldn't get default-timeout: %v", err)
	}
	if timeout != configTimeout {
		t.Fatalf("expected timeout from config to be returned")
	}
}

func TestGetResolutionTimeoutCustomIdentifier(t *testing.T) {
	resolver := Resolver{}
	defaultTimeout := 30 * time.Minute
	configTimeout := 5 * time.Second
	identifierConfigTImeout := 10 * time.Second
	config := map[string]string{
		DefaultTimeoutKey:          configTimeout.String(),
		"foo." + DefaultTimeoutKey: identifierConfigTImeout.String(),
	}
	ctx := framework.InjectResolverConfigToContext(t.Context(), config)
	timeout, err := resolver.GetResolutionTimeout(ctx, defaultTimeout, map[string]string{"configKey": "foo"})
	if err != nil {
		t.Fatalf("couldn't get default-timeout: %v", err)
	}
	if timeout != identifierConfigTImeout {
		t.Fatalf("expected timeout from config to be returned")
	}
}

func TestResolveNotEnabled(t *testing.T) {
	resolver := Resolver{}

	var err error

	someParams := map[string]string{
		PathParam:     "bar",
		RevisionParam: "baz",
	}
	_, err = resolver.Resolve(resolverDisabledContext(), toParams(someParams))
	if err == nil {
		t.Fatalf("expected disabled err")
	}
	if d := cmp.Diff(disabledError, err.Error()); d != "" {
		t.Errorf("unexpected error: %s", diff.PrintWantGot(d))
	}
}

type params struct {
	url         string
	revision    string
	pathInRepo  string
	org         string
	repo        string
	token       string
	tokenKey    string
	namespace   string
	serverURL   string
	scmType     string
	configKey   string
	gitToken    string
	gitTokenKey string
}

func TestResolve(t *testing.T) {
	objTemplate := "{\"apiVersion\": \"tekton.dev/v1\", \"kind\": \"%s\", \"metadata\": {\"name\": \"%s\"}}"
	mainContent := fmt.Sprintf(objTemplate, "Pipeline", "released content in main branch and in tag v1")
	oldBranchContent := fmt.Sprintf(objTemplate, "Pipeline", "oldcontent in test branch")
	newBranchContent := fmt.Sprintf(objTemplate, "Pipeline", "new content in test branch")

	// local repo set up for anonymous cloning
	// ----
	commits := []commitForRepo{{
		Dir:      "foo/",
		Filename: "old",
		Content:  oldBranchContent,
		Branch:   "test-branch",
	}, {
		Dir:      "foo/",
		Filename: "new",
		Content:  newBranchContent,
		Branch:   "test-branch",
	}, {
		Dir:      "./",
		Filename: "released",
		Content:  mainContent,
		Tag:      "v1",
	}}

	anonFakeRepoURL, commitSHAsInAnonRepo := createTestRepo(t, commits)

	// Clone integration tests use local filesystem paths which are
	// rejected by validateRepoURL in production. Override the validator
	// for the duration of this test so the clone path can be exercised.
	t.Cleanup(SetValidateRepoURLForTesting(func(_ string) bool { return true }))

	// local repo set up for scm cloning
	// ----
	testOrg := "test-org"
	testRepo := "test-repo"

	refsDir := filepath.Join("testdata", "test-org", "test-repo", "refs")
	mainPipelineYAML, err := os.ReadFile(filepath.Join(refsDir, "main", "pipelines", "example-pipeline.yaml"))
	if err != nil {
		t.Fatalf("couldn't read main pipeline: %v", err)
	}
	otherPipelineYAML, err := os.ReadFile(filepath.Join(refsDir, "other", "pipelines", "example-pipeline.yaml"))
	if err != nil {
		t.Fatalf("couldn't read other pipeline: %v", err)
	}

	mainTaskYAML, err := os.ReadFile(filepath.Join(refsDir, "main", "tasks", "example-task.yaml"))
	if err != nil {
		t.Fatalf("couldn't read main task: %v", err)
	}

	commitSHAsInSCMRepo := []string{"abc", "xyz"}

	scmFakeRepoURL := fmt.Sprintf("https://fake/%s/%s.git", testOrg, testRepo)
	resolver := &Resolver{
		clientFunc: func(driver, serverURL, token string) (scmclient.SCMClient, error) {
			return &scmclient.FakeSCMClient{
				FileContent: map[string][]byte{
					testOrg + "/" + testRepo + "/tasks/example-task.yaml/main":          mainTaskYAML,
					testOrg + "/" + testRepo + "/tasks/example-task.yaml/other":         mainTaskYAML,
					testOrg + "/" + testRepo + "/pipelines/example-pipeline.yaml/main":  mainPipelineYAML,
					testOrg + "/" + testRepo + "/pipelines/example-pipeline.yaml/other": otherPipelineYAML,
				},
				CommitSHAs: map[string]string{
					testOrg + "/" + testRepo + "/main":  commitSHAsInSCMRepo[0],
					testOrg + "/" + testRepo + "/other": commitSHAsInSCMRepo[1],
				},
				CloneURLs: map[string]string{
					testOrg + "/" + testRepo: scmFakeRepoURL,
				},
			}, nil
		},
	}

	testCases := []struct {
		name              string
		args              *params
		config            map[string]string
		apiToken          string
		expectedCommitSHA string
		expectedStatus    *v1beta1.ResolutionRequestStatus
		expectedErr       error
		configIdentifer   string
	}{{
		name: "clone: default revision main",
		args: &params{
			pathInRepo: "./released",
			url:        anonFakeRepoURL,
		},
		expectedCommitSHA: commitSHAsInAnonRepo[2],
		expectedStatus:    resolution.CreateResolutionRequestStatusWithData([]byte(mainContent)),
	}, {
		name: "clone: revision is tag name",
		args: &params{
			revision:   "v1",
			pathInRepo: "./released",
			url:        anonFakeRepoURL,
		},
		expectedCommitSHA: commitSHAsInAnonRepo[2],
		expectedStatus:    resolution.CreateResolutionRequestStatusWithData([]byte(mainContent)),
	}, {
		name: "clone: revision is the full tag name i.e. refs/tags/v1",
		args: &params{
			revision:   "refs/tags/v1",
			pathInRepo: "./released",
			url:        anonFakeRepoURL,
		},
		expectedCommitSHA: commitSHAsInAnonRepo[2],
		expectedStatus:    resolution.CreateResolutionRequestStatusWithData([]byte(mainContent)),
	}, {
		name: "clone: revision is a branch name",
		args: &params{
			revision:   "test-branch",
			pathInRepo: "foo/new",
			url:        anonFakeRepoURL,
		},
		expectedCommitSHA: commitSHAsInAnonRepo[1],
		expectedStatus:    resolution.CreateResolutionRequestStatusWithData([]byte(newBranchContent)),
	}, {
		name: "clone: revision is a specific commit sha",
		args: &params{
			revision:   commitSHAsInAnonRepo[0],
			pathInRepo: "foo/old",
			url:        anonFakeRepoURL,
		},
		expectedCommitSHA: commitSHAsInAnonRepo[0],
		expectedStatus:    resolution.CreateResolutionRequestStatusWithData([]byte(oldBranchContent)),
	}, {
		name: "clone: file does not exist",
		args: &params{
			pathInRepo: "foo/non-exist",
			url:        anonFakeRepoURL,
		},
		expectedErr: createError(`error opening file "foo/non-exist": file does not exist`),
	}, {
		name: "clone: secret for git clone",
		args: &params{
			pathInRepo:  "./released",
			url:         anonFakeRepoURL,
			gitToken:    "token-secret",
			gitTokenKey: "token",
			namespace:   "foo",
		},
		expectedCommitSHA: commitSHAsInAnonRepo[2],
		expectedStatus:    resolution.CreateResolutionRequestStatusWithData([]byte(mainContent)),
	}, {
		name: "clone: secret for git clone does not exist",
		args: &params{
			pathInRepo:  "./released",
			url:         anonFakeRepoURL,
			gitToken:    "non-existent",
			gitTokenKey: "token",
		},
		expectedErr: createError(fmt.Sprintf(common.MessageAuthenticationFailed, "foo")),
	}, {
		name: "clone: revision does not exist",
		args: &params{
			revision:   "non-existent-revision",
			pathInRepo: "foo/new",
			url:        anonFakeRepoURL,
		},
		expectedErr: createError("git fetch error: fatal: couldn't find remote ref non-existent-revision: exit status 128"),
	}, {
		name: "api: successful task from params api information",
		args: &params{
			revision:   "main",
			pathInRepo: "tasks/example-task.yaml",
			org:        testOrg,
			repo:       testRepo,
			token:      "token-secret",
			tokenKey:   "token",
			namespace:  "foo",
		},
		config: map[string]string{
			ServerURLKey: "fake",
			SCMTypeKey:   "fake",
		},
		apiToken:          "some-token",
		expectedCommitSHA: commitSHAsInSCMRepo[0],
		expectedStatus:    resolution.CreateResolutionRequestStatusWithData(mainTaskYAML),
	}, {
		name: "api: successful task",
		args: &params{
			revision:   "main",
			pathInRepo: "tasks/example-task.yaml",
			org:        testOrg,
			repo:       testRepo,
		},
		config: map[string]string{
			ServerURLKey:          "fake",
			SCMTypeKey:            "fake",
			APISecretNameKey:      "token-secret",
			APISecretKeyKey:       "token",
			APISecretNamespaceKey: system.Namespace(),
		},
		apiToken:          "some-token",
		expectedCommitSHA: commitSHAsInSCMRepo[0],
		expectedStatus:    resolution.CreateResolutionRequestStatusWithData(mainTaskYAML),
	}, {
		name: "api: successful task from params api information with identifier",
		args: &params{
			revision:   "main",
			pathInRepo: "tasks/example-task.yaml",
			org:        testOrg,
			repo:       testRepo,
			token:      "token-secret",
			tokenKey:   "token",
			namespace:  "foo",
			configKey:  "test",
		},
		config: map[string]string{
			"test." + ServerURLKey: "fake",
			"test." + SCMTypeKey:   "fake",
		},
		configIdentifer:   "test.",
		apiToken:          "some-token",
		expectedCommitSHA: commitSHAsInSCMRepo[0],
		expectedStatus:    resolution.CreateResolutionRequestStatusWithData(mainTaskYAML),
	}, {
		name: "api: successful task with identifier",
		args: &params{
			revision:   "main",
			pathInRepo: "tasks/example-task.yaml",
			org:        testOrg,
			repo:       testRepo,
			configKey:  "test",
		},
		config: map[string]string{
			"test." + ServerURLKey:          "fake",
			"test." + SCMTypeKey:            "fake",
			"test." + APISecretNameKey:      "token-secret",
			"test." + APISecretKeyKey:       "token",
			"test." + APISecretNamespaceKey: system.Namespace(),
		},
		configIdentifer:   "test.",
		apiToken:          "some-token",
		expectedCommitSHA: commitSHAsInSCMRepo[0],
		expectedStatus:    resolution.CreateResolutionRequestStatusWithData(mainTaskYAML),
	}, {
		name: "api: successful pipeline",
		args: &params{
			revision:   "main",
			pathInRepo: "pipelines/example-pipeline.yaml",
			org:        testOrg,
			repo:       testRepo,
		},
		config: map[string]string{
			ServerURLKey:          "fake",
			SCMTypeKey:            "fake",
			APISecretNameKey:      "token-secret",
			APISecretKeyKey:       "token",
			APISecretNamespaceKey: system.Namespace(),
		},
		apiToken:          "some-token",
		expectedCommitSHA: commitSHAsInSCMRepo[0],
		expectedStatus:    resolution.CreateResolutionRequestStatusWithData(mainPipelineYAML),
	}, {
		name: "api: successful pipeline with default revision",
		args: &params{
			pathInRepo: "pipelines/example-pipeline.yaml",
			org:        testOrg,
			repo:       testRepo,
		},
		config: map[string]string{
			ServerURLKey:          "fake",
			SCMTypeKey:            "fake",
			APISecretNameKey:      "token-secret",
			APISecretKeyKey:       "token",
			APISecretNamespaceKey: system.Namespace(),
			DefaultRevisionKey:    "other",
		},
		apiToken:          "some-token",
		expectedCommitSHA: commitSHAsInSCMRepo[1],
		expectedStatus:    resolution.CreateResolutionRequestStatusWithData(otherPipelineYAML),
	}, {
		name: "api: successful override scm type and server URL from user params",

		args: &params{
			revision:   "main",
			pathInRepo: "tasks/example-task.yaml",
			org:        testOrg,
			repo:       testRepo,
			token:      "token-secret",
			tokenKey:   "token",
			namespace:  "foo",
			scmType:    "fake",
			serverURL:  "fake",
		},
		config: map[string]string{
			ServerURLKey: "notsofake",
			SCMTypeKey:   "definitivelynotafake",
		},
		apiToken:          "some-token",
		expectedCommitSHA: commitSHAsInSCMRepo[0],
		expectedStatus:    resolution.CreateResolutionRequestStatusWithData(mainTaskYAML),
	}, {
		name: "api: custom serverURL without token is rejected",
		args: &params{
			revision:   "main",
			pathInRepo: "tasks/example-task.yaml",
			org:        testOrg,
			repo:       testRepo,
			serverURL:  "https://attacker.example.com",
			scmType:    "github",
		},
		config: map[string]string{
			ServerURLKey:          "fake",
			SCMTypeKey:            "fake",
			APISecretNameKey:      "token-secret",
			APISecretKeyKey:       "token",
			APISecretNamespaceKey: system.Namespace(),
		},
		apiToken:       "some-token",
		expectedStatus: resolution.CreateResolutionRequestFailureStatus(),
		expectedErr:    createError(`custom serverURL "https://attacker.example.com" requires a token parameter; the system token cannot be sent to a non-default server URL`),
	}, {
		name: "api: custom serverURL with user-provided token is allowed",
		args: &params{
			revision:   "main",
			pathInRepo: "tasks/example-task.yaml",
			org:        testOrg,
			repo:       testRepo,
			serverURL:  "fake",
			scmType:    "fake",
			token:      "token-secret",
			tokenKey:   "token",
			namespace:  "foo",
		},
		config: map[string]string{
			ServerURLKey: "notsofake",
			SCMTypeKey:   "definitivelynotafake",
		},
		apiToken:          "some-token",
		expectedCommitSHA: commitSHAsInSCMRepo[0],
		expectedStatus:    resolution.CreateResolutionRequestStatusWithData(mainTaskYAML),
	}, {
		name: "api: serverURL matching system config without token is allowed",
		args: &params{
			revision:   "main",
			pathInRepo: "tasks/example-task.yaml",
			org:        testOrg,
			repo:       testRepo,
			serverURL:  "fake",
			scmType:    "fake",
		},
		config: map[string]string{
			ServerURLKey:          "fake",
			SCMTypeKey:            "fake",
			APISecretNameKey:      "token-secret",
			APISecretKeyKey:       "token",
			APISecretNamespaceKey: system.Namespace(),
		},
		apiToken:          "some-token",
		expectedCommitSHA: commitSHAsInSCMRepo[0],
		expectedStatus:    resolution.CreateResolutionRequestStatusWithData(mainTaskYAML),
	}, {
		name: "api: file does not exist",
		args: &params{
			revision:   "main",
			pathInRepo: "pipelines/other-pipeline.yaml",
			org:        testOrg,
			repo:       testRepo,
		},
		config: map[string]string{
			ServerURLKey:          "fake",
			SCMTypeKey:            "fake",
			APISecretNameKey:      "token-secret",
			APISecretKeyKey:       "token",
			APISecretNamespaceKey: system.Namespace(),
		},
		apiToken:       "some-token",
		expectedStatus: resolution.CreateResolutionRequestFailureStatus(),
		expectedErr:    createError("couldn't fetch resource content: file pipelines/other-pipeline.yaml does not exist"),
	}, {
		name: "api: token not found",
		args: &params{
			revision:   "main",
			pathInRepo: "pipelines/example-pipeline.yaml",
			org:        testOrg,
			repo:       testRepo,
		},
		config: map[string]string{
			ServerURLKey:          "fake",
			SCMTypeKey:            "fake",
			APISecretNameKey:      "token-secret",
			APISecretKeyKey:       "token",
			APISecretNamespaceKey: system.Namespace(),
		},
		expectedStatus: resolution.CreateResolutionRequestFailureStatus(),
		expectedErr:    createError(fmt.Sprintf(common.MessageAuthenticationFailed, system.Namespace())),
	}, {
		name: "api: token secret name not specified",
		args: &params{
			revision:   "main",
			pathInRepo: "pipelines/example-pipeline.yaml",
			org:        testOrg,
			repo:       testRepo,
		},
		config: map[string]string{
			ServerURLKey:          "fake",
			SCMTypeKey:            "fake",
			APISecretKeyKey:       "token",
			APISecretNamespaceKey: system.Namespace(),
		},
		apiToken:       "some-token",
		expectedStatus: resolution.CreateResolutionRequestFailureStatus(),
		expectedErr:    createError("cannot get API token, required when specifying 'repo' param, 'api-token-secret-name' not specified in config"),
	}, {
		name: "api: token secret key not specified",
		args: &params{
			revision:   "main",
			pathInRepo: "pipelines/example-pipeline.yaml",
			org:        testOrg,
			repo:       testRepo,
		},
		config: map[string]string{
			ServerURLKey:          "fake",
			SCMTypeKey:            "fake",
			APISecretNameKey:      "token-secret",
			APISecretNamespaceKey: system.Namespace(),
		},
		apiToken:       "some-token",
		expectedStatus: resolution.CreateResolutionRequestFailureStatus(),
		expectedErr:    createError("cannot get API token, required when specifying 'repo' param, 'api-token-secret-key' not specified in config"),
	}, {
		name: "api: SCM type not specified",
		args: &params{
			revision:   "main",
			pathInRepo: "pipelines/example-pipeline.yaml",
			org:        testOrg,
			repo:       testRepo,
		},
		config: map[string]string{
			APISecretNameKey:      "token-secret",
			APISecretKeyKey:       "token",
			APISecretNamespaceKey: system.Namespace(),
		},
		apiToken:          "some-token",
		expectedCommitSHA: commitSHAsInSCMRepo[0],
		expectedStatus:    resolution.CreateResolutionRequestStatusWithData(mainPipelineYAML),
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, _ := ttesting.SetupFakeContext(t)

			cfg := tc.config
			if cfg == nil {
				cfg = make(map[string]string)
			}
			cfg[tc.configIdentifer+DefaultTimeoutKey] = "1m"
			if cfg[tc.configIdentifer+DefaultRevisionKey] == "" {
				cfg[tc.configIdentifer+DefaultRevisionKey] = "main"
			}

			request := createRequest(tc.args)

			d := test.Data{
				ConfigMaps: []*corev1.ConfigMap{{
					ObjectMeta: metav1.ObjectMeta{
						Name:      ConfigMapName,
						Namespace: resolverconfig.ResolversNamespace(system.Namespace()),
					},
					Data: cfg,
				}, {
					ObjectMeta: metav1.ObjectMeta{
						Namespace: resolverconfig.ResolversNamespace(system.Namespace()),
						Name:      resolverconfig.GetFeatureFlagsConfigName(),
					},
					Data: map[string]string{
						"enable-git-resolver": "true",
					},
				}},
				ResolutionRequests: []*v1beta1.ResolutionRequest{request},
			}

			var expectedStatus *v1beta1.ResolutionRequestStatus
			if tc.expectedStatus != nil {
				expectedStatus = tc.expectedStatus.DeepCopy()

				if tc.expectedErr == nil {
					// status.annotations
					if expectedStatus.Annotations == nil {
						expectedStatus.Annotations = make(map[string]string)
					}
					expectedStatus.Annotations[common.AnnotationKeyContentType] = "application/x-yaml"
					expectedStatus.Annotations[AnnotationKeyRevision] = tc.expectedCommitSHA
					expectedStatus.Annotations[AnnotationKeyPath] = tc.args.pathInRepo

					if tc.args.url != "" {
						expectedStatus.Annotations[AnnotationKeyURL] = anonFakeRepoURL
					} else {
						expectedStatus.Annotations[AnnotationKeyOrg] = testOrg
						expectedStatus.Annotations[AnnotationKeyRepo] = testRepo
						expectedStatus.Annotations[AnnotationKeyURL] = scmFakeRepoURL
					}

					// status.refSource
					expectedStatus.RefSource = &pipelinev1.RefSource{
						URI: "git+" + expectedStatus.Annotations[AnnotationKeyURL],
						Digest: map[string]string{
							"sha1": tc.expectedCommitSHA,
						},
						EntryPoint: tc.args.pathInRepo,
					}
					expectedStatus.Source = expectedStatus.RefSource
				} else {
					expectedStatus.Status.Conditions[0].Message = tc.expectedErr.Error()
				}
			}

			frtesting.RunResolverReconcileTest(ctx, t, d, resolver, request, expectedStatus, tc.expectedErr, func(resolver framework.Resolver, testAssets test.Assets) {
				var secretName, secretNameKey, secretNamespace string
				if tc.config[tc.configIdentifer+APISecretNameKey] != "" && tc.config[tc.configIdentifer+APISecretNamespaceKey] != "" && tc.config[tc.configIdentifer+APISecretKeyKey] != "" && tc.apiToken != "" {
					secretName, secretNameKey, secretNamespace = tc.config[tc.configIdentifer+APISecretNameKey], tc.config[tc.configIdentifer+APISecretKeyKey], tc.config[tc.configIdentifer+APISecretNamespaceKey]
				}

				if tc.args.token != "" && tc.args.namespace != "" && tc.args.tokenKey != "" {
					secretName, secretNameKey, secretNamespace = tc.args.token, tc.args.tokenKey, tc.args.namespace
				}

				if tc.args.gitToken != "" && tc.args.gitTokenKey != "" && tc.args.namespace != "" {
					secretName, secretNameKey, secretNamespace = tc.args.gitToken, tc.args.gitTokenKey, tc.args.namespace
				}
				if secretName == "" || secretNameKey == "" || secretNamespace == "" {
					return
				}
				tokenSecret := &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      secretName,
						Namespace: secretNamespace,
					},
					Data: map[string][]byte{
						secretNameKey: []byte(base64.StdEncoding.Strict().EncodeToString([]byte(tc.apiToken))),
					},
					Type: corev1.SecretTypeOpaque,
				}
				if _, err := testAssets.Clients.Kube.CoreV1().Secrets(secretNamespace).Create(ctx, tokenSecret, metav1.CreateOptions{}); err != nil {
					t.Fatalf("failed to create test token secret: %v", err)
				}
			})
		})
	}
}

func createRequest(args *params) *v1beta1.ResolutionRequest {
	rr := &v1beta1.ResolutionRequest{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "resolution.tekton.dev/v1beta1",
			Kind:       "ResolutionRequest",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:              "rr",
			Namespace:         "foo",
			CreationTimestamp: metav1.Time{Time: time.Now()},
			Labels: map[string]string{
				common.LabelKeyResolverType: labelValueGitResolverType,
			},
		},
		Spec: v1beta1.ResolutionRequestSpec{
			Params: []pipelinev1.Param{{
				Name:  PathParam,
				Value: *pipelinev1.NewStructuredValues(args.pathInRepo),
			}},
		},
	}

	if args.revision != "" {
		rr.Spec.Params = append(rr.Spec.Params, pipelinev1.Param{
			Name:  RevisionParam,
			Value: *pipelinev1.NewStructuredValues(args.revision),
		})
	}

	if args.serverURL != "" {
		rr.Spec.Params = append(rr.Spec.Params, pipelinev1.Param{
			Name:  ServerURLParam,
			Value: *pipelinev1.NewStructuredValues(args.serverURL),
		})
	}
	if args.scmType != "" {
		rr.Spec.Params = append(rr.Spec.Params, pipelinev1.Param{
			Name:  ScmTypeParam,
			Value: *pipelinev1.NewStructuredValues(args.scmType),
		})
	}

	if args.url != "" {
		rr.Spec.Params = append(rr.Spec.Params, pipelinev1.Param{
			Name:  UrlParam,
			Value: *pipelinev1.NewStructuredValues(args.url),
		})
		if args.gitToken != "" {
			rr.Spec.Params = append(rr.Spec.Params, pipelinev1.Param{
				Name:  GitTokenParam,
				Value: *pipelinev1.NewStructuredValues(args.gitToken),
			})
			rr.Spec.Params = append(rr.Spec.Params, pipelinev1.Param{
				Name:  GitTokenKeyParam,
				Value: *pipelinev1.NewStructuredValues(args.gitTokenKey),
			})
		}
	} else {
		rr.Spec.Params = append(rr.Spec.Params, pipelinev1.Param{
			Name:  RepoParam,
			Value: *pipelinev1.NewStructuredValues(args.repo),
		})
		rr.Spec.Params = append(rr.Spec.Params, pipelinev1.Param{
			Name:  OrgParam,
			Value: *pipelinev1.NewStructuredValues(args.org),
		})
		if args.token != "" {
			rr.Spec.Params = append(rr.Spec.Params, pipelinev1.Param{
				Name:  TokenParam,
				Value: *pipelinev1.NewStructuredValues(args.token),
			})
			rr.Spec.Params = append(rr.Spec.Params, pipelinev1.Param{
				Name:  TokenKeyParam,
				Value: *pipelinev1.NewStructuredValues(args.tokenKey),
			})
		}
	}

	if args.configKey != "" {
		rr.Spec.Params = append(rr.Spec.Params, pipelinev1.Param{
			Name:  ConfigKeyParam,
			Value: *pipelinev1.NewStructuredValues(args.configKey),
		})
	}

	return rr
}

func resolverDisabledContext() context.Context {
	return frtesting.ContextWithGitResolverDisabled(context.Background())
}

func createError(msg string) error {
	return &common.GetResourceError{
		ResolverName: gitResolverName,
		Key:          "foo/rr",
		Original:     errors.New(msg),
	}
}

func toParams(m map[string]string) []pipelinev1.Param {
	var params []pipelinev1.Param

	for k, v := range m {
		params = append(params, pipelinev1.Param{
			Name:  k,
			Value: *pipelinev1.NewStructuredValues(v),
		})
	}

	return params
}

func TestGetAPITokenUserSpecifiedEmptyNamespace(t *testing.T) {
	ctx := framework.InjectResolverConfigToContext(t.Context(), map[string]string{
		ServerURLKey:     "fake",
		SCMTypeKey:       "fake",
		APISecretNameKey: "config-secret",
		APISecretKeyKey:  "token",
	})
	resolver := &GitResolver{
		Logger: zap.NewNop().Sugar(),
		Cache:  cache.NewLRUExpireCache(10),
		TTL:    1 * time.Minute,
		Params: map[string]string{},
	}
	// User-specified secret with empty namespace — simulates RequestNamespace returning ""
	apiSecret := &secretCacheKey{
		name: "user-secret",
		key:  "token",
		ns:   "",
	}
	_, err := resolver.getAPIToken(ctx, apiSecret, APISecretNameKey)
	if err == nil {
		t.Fatal("expected error when user-specified secret has empty namespace, got nil")
	}
	expectedErr := common.MessageMissingRequestNamespace
	if err.Error() != expectedErr {
		t.Errorf("expected error %q, got %q", expectedErr, err.Error())
	}
	if strings.Contains(err.Error(), "user-secret") {
		t.Error("error message should not contain the secret name")
	}
}

func TestGetAPITokenConfigSourcedFallback(t *testing.T) {
	ctx := framework.InjectResolverConfigToContext(t.Context(), map[string]string{
		ServerURLKey:          "fake",
		SCMTypeKey:            "fake",
		APISecretNameKey:      "config-secret",
		APISecretKeyKey:       "token",
		APISecretNamespaceKey: "config-ns",
	})
	resolver := &GitResolver{
		Logger:     zap.NewNop().Sugar(),
		Cache:      cache.NewLRUExpireCache(10),
		TTL:        1 * time.Minute,
		KubeClient: fakekubeclient.NewSimpleClientset(),
		Params:     map[string]string{},
	}
	// Config-sourced secret (apiSecret == nil) — should fall back to config namespace
	_, err := resolver.getAPIToken(ctx, nil, APISecretNameKey)
	if err == nil {
		t.Fatal("expected error (secret not found), got nil")
	}
	// Should use the config namespace, not error about missing namespace
	expectedErr := fmt.Sprintf(common.MessageAuthenticationFailed, "config-ns")
	if err.Error() != expectedErr {
		t.Errorf("expected error %q, got %q", expectedErr, err.Error())
	}
	if strings.Contains(err.Error(), "config-secret") {
		t.Error("error message should not contain the secret name")
	}
}

func TestGetScmConfigForParamConfigKey(t *testing.T) {
	tests := []struct {
		name           string
		wantErr        bool
		expectedErr    string
		config         map[string]string
		expectedConfig ScmConfig
		params         map[string]string
	}{
		{
			name:           "no config",
			config:         map[string]string{},
			expectedConfig: ScmConfig{},
		},
		{
			name: "default config",
			config: map[string]string{
				DefaultURLKey:      "https://github.com",
				DefaultRevisionKey: "main",
				DefaultOrgKey:      "tektoncd",
			},
			expectedConfig: ScmConfig{
				URL:      "https://github.com",
				Revision: "main",
				Org:      "tektoncd",
			},
		},
		{
			name: "default config with default key",
			config: map[string]string{
				"default." + DefaultURLKey:      "https://github.com",
				"default." + DefaultRevisionKey: "main",
			},
			expectedConfig: ScmConfig{
				URL:      "https://github.com",
				Revision: "main",
			},
		},
		{
			name: "default config with default key and default param",
			config: map[string]string{
				"default." + DefaultURLKey:      "https://github.com",
				"default." + DefaultRevisionKey: "main",
			},
			expectedConfig: ScmConfig{
				URL:      "https://github.com",
				Revision: "main",
			},
			params: map[string]string{
				ConfigKeyParam: "default",
			},
		},
		{
			name: "config with custom key",
			config: map[string]string{
				"test." + DefaultURLKey:      "https://github.com",
				"test." + DefaultRevisionKey: "main",
			},
			expectedConfig: ScmConfig{
				URL:      "https://github.com",
				Revision: "main",
			},
			params: map[string]string{
				ConfigKeyParam: "test",
			},
		},
		{
			name: "config with custom key and no param",
			config: map[string]string{
				"test." + DefaultURLKey:      "https://github.com",
				"test." + DefaultRevisionKey: "main",
			},
			expectedConfig: ScmConfig{},
		},
		{
			name: "config with custom key and no key and param default",
			config: map[string]string{
				DefaultURLKey:                "https://github.com",
				DefaultRevisionKey:           "main",
				"test." + DefaultURLKey:      "https://github1.com",
				"test." + DefaultRevisionKey: "main1",
			},
			expectedConfig: ScmConfig{
				URL:      "https://github.com",
				Revision: "main",
			},
			params: map[string]string{
				ConfigKeyParam: "default",
			},
		},
		{
			name: "config with custom key and no key and param test",
			config: map[string]string{
				DefaultURLKey:                "https://github.com",
				DefaultRevisionKey:           "main",
				"test." + DefaultURLKey:      "https://github1.com",
				"test." + DefaultRevisionKey: "main1",
			},
			expectedConfig: ScmConfig{
				URL:      "https://github1.com",
				Revision: "main1",
			},
			params: map[string]string{
				ConfigKeyParam: "test",
			},
		},
		{
			name: "config with both default and custom key and param default",
			config: map[string]string{
				DefaultURLKey:                "https://github.com",
				DefaultRevisionKey:           "main",
				"test." + DefaultURLKey:      "https://github1.com",
				"test." + DefaultRevisionKey: "main1",
			},
			expectedConfig: ScmConfig{
				URL:      "https://github.com",
				Revision: "main",
			},
			params: map[string]string{
				ConfigKeyParam: "default",
			},
		},
		{
			name: "config with both default and custom key and param test",
			config: map[string]string{
				DefaultURLKey:                "https://github.com",
				DefaultRevisionKey:           "main",
				"test." + DefaultURLKey:      "https://github1.com",
				"test." + DefaultRevisionKey: "main1",
			},
			expectedConfig: ScmConfig{
				URL:      "https://github1.com",
				Revision: "main1",
			},
			params: map[string]string{
				ConfigKeyParam: "test",
			},
		},
		{
			name: "config with both default and custom key and param test2",
			config: map[string]string{
				DefaultURLKey:                "https://github.com",
				DefaultRevisionKey:           "main",
				"test." + DefaultURLKey:      "https://github1.com",
				"test." + DefaultRevisionKey: "main1",
			},
			expectedConfig: ScmConfig{},
			params: map[string]string{
				ConfigKeyParam: "test2",
			},
			wantErr:     true,
			expectedErr: "no git resolver configuration found for configKey test2",
		},
		{
			name: "config with invalid format",
			config: map[string]string{
				"default.." + DefaultURLKey: "https://github.com",
			},
			wantErr:        true,
			expectedErr:    "key default..default-url passed in git resolver configmap is invalid",
			expectedConfig: ScmConfig{},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := framework.InjectResolverConfigToContext(t.Context(), tc.config)
			gitResolverConfig, err := GetScmConfigForParamConfigKey(ctx, tc.params)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("unexpected error parsing git resolver config: %v", err)
				}
				if d := cmp.Diff(tc.expectedErr, err.Error()); d != "" {
					t.Errorf("unexpected error: %s", diff.PrintWantGot(d))
				}
			}
			if d := cmp.Diff(tc.expectedConfig, gitResolverConfig); d != "" {
				t.Errorf("expected config: %s", diff.PrintWantGot(d))
			}
		})
	}
}

func TestResolveWithRetrySucceedsAfterTransientFailure(t *testing.T) {
	config := map[string]string{
		ConfigBackoffDuration: "1ms",
		ConfigBackoffFactor:   "1.0",
		ConfigBackoffJitter:   "0",
		ConfigBackoffSteps:    "3",
		ConfigBackoffCap:      "10ms",
	}
	ctx := framework.InjectResolverConfigToContext(t.Context(), config)

	callCount := 0
	expected := &resolvedGitResource{
		Content:  []byte("hello"),
		Revision: "abc123",
	}

	result, err := ResolveWithRetry(ctx, func() (framework.ResolvedResource, error) {
		callCount++
		if callCount < 3 {
			return nil, errors.New("transient error")
		}
		return expected, nil
	})
	if err != nil {
		t.Fatalf("expected success after retries, got error: %v", err)
	}
	if callCount != 3 {
		t.Fatalf("expected 3 attempts, got %d", callCount)
	}
	if string(result.Data()) != string(expected.Data()) {
		t.Fatalf("expected data %q, got %q", expected.Data(), result.Data())
	}
}

func TestResolveWithRetryExhaustsRetries(t *testing.T) {
	config := map[string]string{
		ConfigBackoffDuration: "1ms",
		ConfigBackoffFactor:   "1.0",
		ConfigBackoffJitter:   "0",
		ConfigBackoffSteps:    "2",
		ConfigBackoffCap:      "10ms",
	}
	ctx := framework.InjectResolverConfigToContext(t.Context(), config)

	callCount := 0
	_, err := ResolveWithRetry(ctx, func() (framework.ResolvedResource, error) {
		callCount++
		return nil, errors.New("persistent error")
	})
	if err == nil {
		t.Fatal("expected error after exhausting retries, got nil")
	}
	if callCount != 2 {
		t.Fatalf("expected 2 attempts (matching steps), got %d", callCount)
	}
}

func TestResolveWithRetryContextCancelled(t *testing.T) {
	config := map[string]string{
		ConfigBackoffSteps: "3",
	}
	ctx := framework.InjectResolverConfigToContext(t.Context(), config)
	ctx, cancel := context.WithCancel(ctx)
	cancel()

	_, err := ResolveWithRetry(ctx, func() (framework.ResolvedResource, error) {
		t.Fatal("fn should not be called with cancelled context")
		return nil, errors.New("unreachable")
	})
	if err == nil {
		t.Fatal("expected error with cancelled context, got nil")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled error, got: %v", err)
	}
}

func TestResolveWithRetryContextCancelledMidBackoff(t *testing.T) {
	config := map[string]string{
		ConfigBackoffDuration: "50ms",
		ConfigBackoffFactor:   "1.0",
		ConfigBackoffJitter:   "0",
		ConfigBackoffSteps:    "5",
		ConfigBackoffCap:      "1s",
	}
	ctx := framework.InjectResolverConfigToContext(t.Context(), config)
	ctx, cancel := context.WithCancel(ctx)

	callCount := 0
	_, err := ResolveWithRetry(ctx, func() (framework.ResolvedResource, error) {
		callCount++
		if callCount == 1 {
			cancel()
		}
		return nil, errors.New("transient error")
	})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled error, got: %v", err)
	}
}

func TestResolveWithRetrySucceedsFirstAttempt(t *testing.T) {
	config := map[string]string{
		ConfigBackoffSteps: "3",
	}
	ctx := framework.InjectResolverConfigToContext(t.Context(), config)

	callCount := 0
	expected := &resolvedGitResource{
		Content:  []byte("hello"),
		Revision: "abc123",
	}

	result, err := ResolveWithRetry(ctx, func() (framework.ResolvedResource, error) {
		callCount++
		return expected, nil
	})
	if err != nil {
		t.Fatalf("expected success, got error: %v", err)
	}
	if callCount != 1 {
		t.Fatalf("expected 1 attempt, got %d", callCount)
	}
	if string(result.Data()) != string(expected.Data()) {
		t.Fatalf("expected data %q, got %q", expected.Data(), result.Data())
	}
}
