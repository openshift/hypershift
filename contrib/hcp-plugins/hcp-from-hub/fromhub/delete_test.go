package fromhub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	hypershiftv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/cmd/cluster/core"
	awsinfra "github.com/openshift/hypershift/cmd/infra/aws"
	awsutil "github.com/openshift/hypershift/cmd/infra/aws/util"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/go-logr/logr"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestNewDeleteAWSCommand(t *testing.T) {
	t.Run("When delete aws runs, it should invoke the delete handler", func(t *testing.T) {
		orig := runDeleteAWSFn
		t.Cleanup(func() { runDeleteAWSFn = orig })
		called := false
		runDeleteAWSFn = func(ctx context.Context, cmd *cobra.Command, hubOpts *Options, destroyOpts *core.DestroyOptions, name string) error {
			called = true
			require.Equal(t, "example", name)
			require.Equal(t, "clusters", hubOpts.Namespace)
			return nil
		}
		cmd := newDeleteAWSCommand(&Options{HostingCluster: "local-cluster", Namespace: "clusters"})
		cmd.SetContext(context.Background())
		cmd.SetArgs([]string{"example"})
		require.NoError(t, cmd.Execute())
		require.True(t, called)
	})

	t.Run("When the aws delete command is built, it should register AWS destroy flags", func(t *testing.T) {
		cmd := newDeleteAWSCommand(&Options{Namespace: "clusters"})
		region, err := cmd.Flags().GetString("region")
		require.NoError(t, err)
		require.Equal(t, "us-east-1", region)
		preserve, err := cmd.Flags().GetBool("preserve-iam")
		require.NoError(t, err)
		require.False(t, preserve)
	})
}

func TestNewDeleteCommand(t *testing.T) {
	t.Run("When delete is given a cluster name without aws, it should reject the command", func(t *testing.T) {
		root := newDeleteCommand(&Options{})
		root.SetArgs([]string{"yikim-test"})
		err := root.Execute()
		require.Error(t, err)
		require.Contains(t, err.Error(), `unknown command "yikim-test" for "delete"`)
	})

	t.Run("When delete is invoked with no arguments, it should tell the user to use delete aws or kubevirt", func(t *testing.T) {
		root := newDeleteCommand(&Options{})
		root.SetArgs([]string{})
		err := root.Execute()
		require.Error(t, err)
		require.Contains(t, err.Error(), "delete aws")
		require.Contains(t, err.Error(), "delete kubevirt")
	})
}

func TestRunDeleteKubevirt(t *testing.T) {
	origPoll := finalizerPollInterval
	t.Cleanup(func() {
		finalizerPollInterval = origPoll
	})
	finalizerPollInterval = 5 * time.Millisecond

	t.Run("When hosting-cluster is omitted, it should return an error", func(t *testing.T) {
		err := runDeleteKubevirt(context.Background(), &Options{Namespace: "clusters"}, "example", time.Second, io.Discard)
		require.Error(t, err)
		require.Contains(t, err.Error(), "--hosting-cluster")
	})

	newHostedCluster := func() *hypershiftv1beta1.HostedCluster {
		hc := &hypershiftv1beta1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "example",
				Namespace:       "clusters",
				ResourceVersion: "3",
				Finalizers:      []string{"hypershift.openshift.io/finalizer"},
			},
		}
		hc.Spec.InfraID = "example-infra"
		hc.Spec.Platform.Type = hypershiftv1beta1.KubevirtPlatform
		return hc
	}

	t.Run("When delete kubevirt runs, it should add the CLI finalizer, delete, then remove the finalizer", func(t *testing.T) {
		var mu sync.Mutex
		var steps []string
		state := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case r.Method == http.MethodGet:
				steps = append(steps, "GET")
				hc := newHostedCluster()
				switch state {
				case 2:
					hc.Finalizers = []string{"hypershift.openshift.io/finalizer", cliDestroyFinalizer}
					state = 3
				case 3:
					hc.Finalizers = []string{cliDestroyFinalizer}
				}
				writeHostedClusterJSON(w, hc)
			case r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/finalizers"):
				switch decodeFinalizersOperation(r) {
				case "add":
					steps = append(steps, "PATCH_ADD")
					state = 1
					hc := newHostedCluster()
					hc.Finalizers = append(hc.Finalizers, cliDestroyFinalizer)
					writeHostedClusterJSON(w, hc)
				case "remove":
					steps = append(steps, "PATCH_REMOVE")
					writeHostedClusterJSON(w, newHostedCluster())
				default:
					http.Error(w, "unexpected operation", http.StatusBadRequest)
				}
			case r.Method == http.MethodDelete:
				steps = append(steps, "DELETE")
				state = 2
				w.WriteHeader(http.StatusOK)
			default:
				http.Error(w, "unexpected", http.StatusBadRequest)
			}
		}))
		defer server.Close()

		opts := &Options{testProxyURL: server.URL, HostingCluster: "local-cluster", Namespace: "clusters"}
		err := runDeleteKubevirt(context.Background(), opts, "example", time.Second, io.Discard)
		require.NoError(t, err)

		mu.Lock()
		defer mu.Unlock()
		require.Equal(t, []string{"GET", "PATCH_ADD", "DELETE", "GET", "GET", "GET", "GET", "PATCH_REMOVE"}, steps)
	})

	t.Run("When delete kubevirt is used on an AWS HostedCluster, it should return an error before teardown", func(t *testing.T) {
		var methods []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			methods = append(methods, r.Method)
			hc := newHostedCluster()
			hc.Spec.Platform.Type = hypershiftv1beta1.AWSPlatform
			writeHostedClusterJSON(w, hc)
		}))
		defer server.Close()

		err := runDeleteKubevirt(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example", time.Second, io.Discard)
		require.Error(t, err)
		require.Contains(t, err.Error(), "AWS")
		require.Contains(t, err.Error(), "delete aws")
		require.Equal(t, []string{http.MethodGet}, methods)
	})
}

func restoreDeleteAWSHooks(t *testing.T) {
	t.Helper()
	origDestroy := destroyAWSInfraFn
	origPoll := finalizerPollInterval
	origResolveAccount := resolveDeleteAWSAccountFn
	t.Cleanup(func() {
		destroyAWSInfraFn = origDestroy
		finalizerPollInterval = origPoll
		resolveDeleteAWSAccountFn = origResolveAccount
	})
	finalizerPollInterval = 5 * time.Millisecond
	resolveDeleteAWSAccountFn = func(context.Context, awsutil.AWSCredentialsOptions, string) (awsCallerIdentity, error) {
		return awsCallerIdentity{
			Account: "123456789012",
			Arn:     "arn:aws:sts::123456789012:assumed-role/example/session",
		}, nil
	}
}

// testDeleteAWSCredentials returns explicit STS credentials that pass
// validateDeleteAWSCredentials (the network side is stubbed separately).
func testDeleteAWSCredentials(t *testing.T) awsutil.AWSCredentialsOptions {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sts.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"Credentials":{"AccessKeyId":"A","SecretAccessKey":"B","SessionToken":"C","Expiration":"2099-01-01T00:00:00Z"}}`), 0o600))
	return awsutil.AWSCredentialsOptions{
		RoleArn:            "arn:aws:iam::123456789012:role/example",
		STSCredentialsFile: path,
	}
}

func newAWSDeleteTestHC() *hypershiftv1beta1.HostedCluster {
	hc := &hypershiftv1beta1.HostedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "example",
			Namespace:       "clusters",
			UID:             "uid-example",
			ResourceVersion: "3",
			Finalizers:      []string{"hypershift.openshift.io/finalizer"},
		},
	}
	hc.Spec.InfraID = "example-infra"
	hc.Spec.Platform.Type = hypershiftv1beta1.AWSPlatform
	hc.Spec.Platform.AWS = &hypershiftv1beta1.AWSPlatformSpec{Region: "us-west-2"}
	hc.Spec.DNS.BaseDomain = "example.com"
	return hc
}

func writeHostedClusterJSON(w http.ResponseWriter, hc *hypershiftv1beta1.HostedCluster) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"hostedCluster": hc})
}

func decodeFinalizersOperation(r *http.Request) string {
	var req finalizersRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return ""
	}
	return req.Operation
}

func newAWSDeleteTestCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "aws"}
	cmd.Flags().String("infra-id", "", "")
	cmd.Flags().String("region", "us-east-1", "")
	cmd.Flags().String("base-domain", "", "")
	return cmd
}

func TestRunDeleteAWS(t *testing.T) {
	restoreDeleteAWSHooks(t)

	t.Run("When delete aws runs, it should add the CLI finalizer, delete, destroy AWS, then remove the finalizer", testRunDeleteAWSHappyPath)
	t.Run("When the HostedCluster is already gone after AWS destroy, delete aws should still succeed", testRunDeleteAWSGoneAfterDestroy)
	t.Run("When finalizer removal fails, it should return the proxy error", testRunDeleteAWSFinalizerRemovalFails)
	t.Run("When AWS destroy fails, it should not remove the CLI finalizer", testRunDeleteAWSDestroyFails)
	t.Run("When HostedCluster is already Terminating with only the CLI finalizer, it should retry without DELETE", testRunDeleteAWSAlreadyTerminating)
	t.Run("When delete aws is used on a KubeVirt HostedCluster, it should return an error and not destroy AWS", testRunDeleteAWSKubevirtRejected)
	t.Run("When the HostedCluster UID changes during wait, it should abort infrastructure teardown", testRunDeleteAWSUIDChanged)
	t.Run("When hosting-cluster is omitted, it should return an error", testRunDeleteAWSRequiresHosting)
	t.Run("When --infra-id is set to an empty value, it should return an error before contacting the proxy", testRunDeleteAWSEmptyInfraID)
	t.Run("When the HostedCluster has no infraID, it should abort before any hosting-cluster mutation", testRunDeleteAWSMissingInfraID)
	t.Run("When the AWS account does not match the HostedCluster roles, it should abort before any hosting-cluster mutation", testRunDeleteAWSAccountMismatch)
	t.Run("When no explicit AWS credentials are given, it should return an error before contacting the proxy", testRunDeleteAWSNoCredentials)
}

func testRunDeleteAWSEmptyInfraID(t *testing.T) {
	cmd := newAWSDeleteTestCommand()
	require.NoError(t, cmd.ParseFlags([]string{"--infra-id="}))
	err := runDeleteAWS(context.Background(), cmd, &Options{
		testProxyURL:   "http://127.0.0.1:1",
		HostingCluster: "local-cluster",
		Namespace:      "clusters",
	}, &core.DestroyOptions{
		Name: "example",
		Log:  logr.Discard(),
		AWSPlatform: core.AWSPlatformDestroyOptions{
			Region:      "us-east-1",
			Credentials: testDeleteAWSCredentials(t),
		},
	}, "example")
	require.Error(t, err)
	require.Contains(t, err.Error(), "--infra-id cannot be empty")
}

func testRunDeleteAWSRequiresHosting(t *testing.T) {
	err := runDeleteAWS(context.Background(), newAWSDeleteTestCommand(), &Options{Namespace: "clusters"}, &core.DestroyOptions{
		Name: "example",
		Log:  logr.Discard(),
	}, "example")
	require.Error(t, err)
	require.Contains(t, err.Error(), "--hosting-cluster")
}

func testRunDeleteAWSMissingInfraID(t *testing.T) {
	var mu sync.Mutex
	var methods []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		methods = append(methods, r.Method)
		mu.Unlock()
		hc := newAWSDeleteTestHC()
		hc.Spec.InfraID = ""
		writeHostedClusterJSON(w, hc)
	}))
	defer server.Close()

	awsCalled := false
	destroyAWSInfraFn = func(ctx context.Context, o *core.DestroyOptions) error {
		awsCalled = true
		return nil
	}
	err := runDeleteAWS(context.Background(), newAWSDeleteTestCommand(), &Options{
		testProxyURL:   server.URL,
		HostingCluster: "local-cluster",
		Namespace:      "clusters",
	}, &core.DestroyOptions{
		Name:               "example",
		ClusterGracePeriod: time.Second,
		Log:                logr.Discard(),
		AWSPlatform: core.AWSPlatformDestroyOptions{
			Region:      "us-east-1",
			Credentials: testDeleteAWSCredentials(t),
		},
	}, "example")
	require.Error(t, err)
	require.Contains(t, err.Error(), "spec.infraID")
	require.Contains(t, err.Error(), "nothing was deleted")
	require.False(t, awsCalled)
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{http.MethodGet}, methods)
}

func testRunDeleteAWSAccountMismatch(t *testing.T) {
	var mu sync.Mutex
	var methods []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		methods = append(methods, r.Method)
		mu.Unlock()
		hc := newAWSDeleteTestHC()
		hc.Spec.Platform.AWS.RolesRef = hypershiftv1beta1.AWSRolesRef{
			IngressARN: "arn:aws:iam::999999999999:role/example-ingress",
		}
		writeHostedClusterJSON(w, hc)
	}))
	defer server.Close()

	awsCalled := false
	destroyAWSInfraFn = func(ctx context.Context, o *core.DestroyOptions) error {
		awsCalled = true
		return nil
	}
	err := runDeleteAWS(context.Background(), newAWSDeleteTestCommand(), &Options{
		testProxyURL:   server.URL,
		HostingCluster: "local-cluster",
		Namespace:      "clusters",
	}, &core.DestroyOptions{
		Name:               "example",
		ClusterGracePeriod: time.Second,
		Log:                logr.Discard(),
		AWSPlatform: core.AWSPlatformDestroyOptions{
			Region:      "us-east-1",
			Credentials: testDeleteAWSCredentials(t),
		},
	}, "example")
	require.Error(t, err)
	require.Contains(t, err.Error(), "999999999999")
	require.Contains(t, err.Error(), "wrong account")
	require.False(t, awsCalled)
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{http.MethodGet}, methods)
}

func testRunDeleteAWSNoCredentials(t *testing.T) {
	err := runDeleteAWS(context.Background(), newAWSDeleteTestCommand(), &Options{
		testProxyURL:   "http://127.0.0.1:1",
		HostingCluster: "local-cluster",
		Namespace:      "clusters",
	}, &core.DestroyOptions{
		Name: "example",
		Log:  logr.Discard(),
	}, "example")
	require.Error(t, err)
	require.Contains(t, err.Error(), "sts-creds")
	require.Contains(t, err.Error(), "role-arn")
}

func testRunDeleteAWSHappyPath(t *testing.T) {
	var mu sync.Mutex
	var steps []string
	state := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet:
			steps = append(steps, "GET")
			hc := newAWSDeleteTestHC()
			switch state {
			case 2:
				hc.Finalizers = []string{"hypershift.openshift.io/finalizer", cliDestroyFinalizer}
				state = 3
			case 3:
				hc.Finalizers = []string{cliDestroyFinalizer}
			}
			writeHostedClusterJSON(w, hc)
		case r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/finalizers"):
			switch decodeFinalizersOperation(r) {
			case "add":
				steps = append(steps, "PATCH_ADD")
				state = 1
				hc := newAWSDeleteTestHC()
				hc.Finalizers = append(hc.Finalizers, cliDestroyFinalizer)
				writeHostedClusterJSON(w, hc)
			case "remove":
				steps = append(steps, "PATCH_REMOVE")
				writeHostedClusterJSON(w, newAWSDeleteTestHC())
			default:
				http.Error(w, "unexpected operation", http.StatusBadRequest)
			}
		case r.Method == http.MethodDelete:
			steps = append(steps, "DELETE")
			state = 2
			w.WriteHeader(http.StatusOK)
		default:
			http.Error(w, "unexpected", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	awsCalled := false
	destroyAWSInfraFn = func(ctx context.Context, o *core.DestroyOptions) error {
		mu.Lock()
		steps = append(steps, "AWS")
		mu.Unlock()
		awsCalled = true
		require.Equal(t, "example-infra", o.InfraID)
		require.Equal(t, "us-west-2", o.AWSPlatform.Region)
		require.Equal(t, "example.com", o.AWSPlatform.BaseDomain)
		return nil
	}

	err := runDeleteAWS(context.Background(), newAWSDeleteTestCommand(), &Options{
		testProxyURL:   server.URL,
		HostingCluster: "local-cluster",
		Namespace:      "clusters",
	}, &core.DestroyOptions{
		Name:               "example",
		Namespace:          "clusters",
		ClusterGracePeriod: time.Second,
		Log:                logr.Discard(),
		AWSPlatform: core.AWSPlatformDestroyOptions{
			Region:      "us-east-1",
			Credentials: testDeleteAWSCredentials(t),
		},
	}, "example")
	require.NoError(t, err)
	require.True(t, awsCalled)
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"GET", "GET", "PATCH_ADD", "GET", "DELETE", "GET", "GET", "GET", "AWS", "GET", "PATCH_REMOVE"}, steps)
}

func testRunDeleteAWSGoneAfterDestroy(t *testing.T) {
	var mu sync.Mutex
	state := 0
	afterAWS := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet:
			if afterAWS {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			hc := newAWSDeleteTestHC()
			switch state {
			case 2:
				hc.Finalizers = []string{"hypershift.openshift.io/finalizer", cliDestroyFinalizer}
				state = 3
			case 3:
				hc.Finalizers = []string{cliDestroyFinalizer}
			}
			writeHostedClusterJSON(w, hc)
		case r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/finalizers"):
			if decodeFinalizersOperation(r) == "add" {
				state = 1
				writeHostedClusterJSON(w, newAWSDeleteTestHC())
				return
			}
			http.Error(w, "unexpected", http.StatusBadRequest)
		case r.Method == http.MethodDelete:
			state = 2
			w.WriteHeader(http.StatusOK)
		default:
			http.Error(w, "unexpected", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	destroyAWSInfraFn = func(ctx context.Context, o *core.DestroyOptions) error {
		mu.Lock()
		afterAWS = true
		mu.Unlock()
		return nil
	}
	err := runDeleteAWS(context.Background(), newAWSDeleteTestCommand(), &Options{
		testProxyURL:   server.URL,
		HostingCluster: "local-cluster",
		Namespace:      "clusters",
	}, &core.DestroyOptions{
		Name:               "example",
		ClusterGracePeriod: time.Second,
		Log:                logr.Discard(),
		AWSPlatform: core.AWSPlatformDestroyOptions{
			Region:      "us-east-1",
			Credentials: testDeleteAWSCredentials(t),
		},
	}, "example")
	require.NoError(t, err)
}

func testRunDeleteAWSFinalizerRemovalFails(t *testing.T) {
	state := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			hc := newAWSDeleteTestHC()
			if state >= 2 {
				hc.Finalizers = []string{cliDestroyFinalizer}
			}
			writeHostedClusterJSON(w, hc)
		case http.MethodPatch:
			if !strings.Contains(r.URL.Path, "/finalizers") {
				http.Error(w, "unexpected", http.StatusBadRequest)
				return
			}
			if decodeFinalizersOperation(r) == "add" {
				state = 1
				writeHostedClusterJSON(w, newAWSDeleteTestHC())
				return
			}
			http.Error(w, "cleanup failed", http.StatusInternalServerError)
		case http.MethodDelete:
			state = 2
			w.WriteHeader(http.StatusOK)
		default:
			http.Error(w, "unexpected", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	destroyAWSInfraFn = func(ctx context.Context, o *core.DestroyOptions) error { return nil }
	err := runDeleteAWS(context.Background(), newAWSDeleteTestCommand(), &Options{
		testProxyURL:   server.URL,
		HostingCluster: "local-cluster",
		Namespace:      "clusters",
	}, &core.DestroyOptions{
		Name:               "example",
		ClusterGracePeriod: time.Second,
		Log:                logr.Discard(),
		AWSPlatform: core.AWSPlatformDestroyOptions{
			Region:      "us-east-1",
			Credentials: testDeleteAWSCredentials(t),
		},
	}, "example")
	require.Error(t, err)
	require.Contains(t, err.Error(), "finalizer removal failed")
}

func testRunDeleteAWSDestroyFails(t *testing.T) {
	var mu sync.Mutex
	var steps []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet:
			steps = append(steps, "GET")
			hc := newAWSDeleteTestHC()
			hc.Finalizers = []string{cliDestroyFinalizer}
			now := metav1.Now()
			hc.DeletionTimestamp = &now
			writeHostedClusterJSON(w, hc)
		case r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/finalizers"):
			steps = append(steps, "PATCH")
			http.Error(w, "should not remove", http.StatusInternalServerError)
		default:
			http.Error(w, "unexpected", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	destroyAWSInfraFn = func(ctx context.Context, o *core.DestroyOptions) error {
		mu.Lock()
		steps = append(steps, "AWS_FAIL")
		mu.Unlock()
		return fmt.Errorf("access denied")
	}
	err := runDeleteAWS(context.Background(), newAWSDeleteTestCommand(), &Options{
		testProxyURL:   server.URL,
		HostingCluster: "local-cluster",
		Namespace:      "clusters",
	}, &core.DestroyOptions{
		Name:               "example",
		ClusterGracePeriod: time.Second,
		Log:                logr.Discard(),
		AWSPlatform: core.AWSPlatformDestroyOptions{
			Region:      "us-east-1",
			Credentials: testDeleteAWSCredentials(t),
		},
	}, "example")
	require.Error(t, err)
	require.Contains(t, err.Error(), "access denied")
	mu.Lock()
	defer mu.Unlock()
	require.NotContains(t, steps, "PATCH")
	require.Contains(t, steps, "AWS_FAIL")
}

func testRunDeleteAWSAlreadyTerminating(t *testing.T) {
	var mu sync.Mutex
	var steps []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet:
			steps = append(steps, "GET")
			hc := newAWSDeleteTestHC()
			hc.Finalizers = []string{cliDestroyFinalizer}
			now := metav1.Now()
			hc.DeletionTimestamp = &now
			writeHostedClusterJSON(w, hc)
		case r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/finalizers"):
			if decodeFinalizersOperation(r) == "remove" {
				steps = append(steps, "PATCH_REMOVE")
				writeHostedClusterJSON(w, newAWSDeleteTestHC())
				return
			}
			http.Error(w, "unexpected patch", http.StatusBadRequest)
		case r.Method == http.MethodDelete:
			steps = append(steps, "DELETE")
			http.Error(w, "should not delete again", http.StatusBadRequest)
		default:
			http.Error(w, "unexpected", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	destroyAWSInfraFn = func(ctx context.Context, o *core.DestroyOptions) error {
		mu.Lock()
		steps = append(steps, "AWS")
		mu.Unlock()
		return nil
	}
	err := runDeleteAWS(context.Background(), newAWSDeleteTestCommand(), &Options{
		testProxyURL:   server.URL,
		HostingCluster: "local-cluster",
		Namespace:      "clusters",
	}, &core.DestroyOptions{
		Name:               "example",
		ClusterGracePeriod: time.Second,
		Log:                logr.Discard(),
		AWSPlatform: core.AWSPlatformDestroyOptions{
			Region:      "us-east-1",
			Credentials: testDeleteAWSCredentials(t),
		},
	}, "example")
	require.NoError(t, err)
	mu.Lock()
	defer mu.Unlock()
	require.NotContains(t, steps, "DELETE")
	require.Contains(t, steps, "AWS")
}

func testRunDeleteAWSKubevirtRejected(t *testing.T) {
	var methods []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		hc := newAWSDeleteTestHC()
		hc.Spec.Platform.Type = hypershiftv1beta1.KubevirtPlatform
		hc.Spec.Platform.AWS = nil
		writeHostedClusterJSON(w, hc)
	}))
	defer server.Close()

	awsCalled := false
	destroyAWSInfraFn = func(ctx context.Context, o *core.DestroyOptions) error {
		awsCalled = true
		return nil
	}
	err := runDeleteAWS(context.Background(), newAWSDeleteTestCommand(), &Options{
		testProxyURL:   server.URL,
		HostingCluster: "local-cluster",
		Namespace:      "clusters",
	}, &core.DestroyOptions{
		Name:               "example",
		ClusterGracePeriod: time.Second,
		Log:                logr.Discard(),
		AWSPlatform: core.AWSPlatformDestroyOptions{
			Region:      "us-east-1",
			Credentials: testDeleteAWSCredentials(t),
		},
	}, "example")
	require.Error(t, err)
	require.Contains(t, err.Error(), "KubeVirt")
	require.Contains(t, err.Error(), "delete kubevirt")
	require.False(t, awsCalled)
	require.Equal(t, []string{http.MethodGet}, methods)
}

func testRunDeleteAWSUIDChanged(t *testing.T) {
	gets := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			hc := newAWSDeleteTestHC()
			if gets == 0 {
				hc.Finalizers = []string{cliDestroyFinalizer}
				now := metav1.Now()
				hc.DeletionTimestamp = &now
			} else {
				hc.UID = "uid-replaced"
				hc.Finalizers = []string{cliDestroyFinalizer}
			}
			gets++
			writeHostedClusterJSON(w, hc)
		default:
			http.Error(w, "unexpected", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	awsCalled := false
	destroyAWSInfraFn = func(ctx context.Context, o *core.DestroyOptions) error {
		awsCalled = true
		return nil
	}
	err := runDeleteAWS(context.Background(), newAWSDeleteTestCommand(), &Options{
		testProxyURL:   server.URL,
		HostingCluster: "local-cluster",
		Namespace:      "clusters",
	}, &core.DestroyOptions{
		Name:               "example",
		ClusterGracePeriod: time.Second,
		Log:                logr.Discard(),
		AWSPlatform: core.AWSPlatformDestroyOptions{
			Region:      "us-east-1",
			Credentials: testDeleteAWSCredentials(t),
		},
	}, "example")
	require.Error(t, err)
	require.Contains(t, err.Error(), "UID")
	require.False(t, awsCalled)
}

func TestRequireHostedClusterPlatform(t *testing.T) {
	t.Run("When the HostedCluster platform matches, it should return nil", func(t *testing.T) {
		hc := &hypershiftv1beta1.HostedCluster{}
		hc.Name = "example"
		hc.Spec.Platform.Type = hypershiftv1beta1.AWSPlatform
		require.NoError(t, requireHostedClusterPlatform(hc, hypershiftv1beta1.AWSPlatform))
	})

	t.Run("When the HostedCluster platform does not match, it should name both platforms", func(t *testing.T) {
		hc := &hypershiftv1beta1.HostedCluster{}
		hc.Name = "example"
		hc.Spec.Platform.Type = hypershiftv1beta1.KubevirtPlatform
		err := requireHostedClusterPlatform(hc, hypershiftv1beta1.AWSPlatform)
		require.Error(t, err)
		require.Contains(t, err.Error(), "KubeVirt")
		require.Contains(t, err.Error(), "AWS")
		require.Contains(t, err.Error(), "delete kubevirt")
	})

	t.Run("When the hosted cluster is nil, it should return an error", func(t *testing.T) {
		err := requireHostedClusterPlatform(nil, hypershiftv1beta1.AWSPlatform)
		require.Error(t, err)
		require.Contains(t, err.Error(), "nil")
	})
}

func TestWaitForCLIFinalizerOnly(t *testing.T) {
	origPoll := finalizerPollInterval
	t.Cleanup(func() { finalizerPollInterval = origPoll })
	finalizerPollInterval = 5 * time.Millisecond

	t.Run("When only the CLI finalizer remains, it should return nil", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hc := newAWSDeleteTestHC()
			hc.Finalizers = []string{cliDestroyFinalizer}
			writeHostedClusterJSON(w, hc)
		}))
		defer server.Close()
		var out bytes.Buffer
		err := waitForCLIFinalizerOnly(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example", time.Second, &out)
		require.NoError(t, err)
		require.Contains(t, out.String(), "ready for cloud teardown")
	})

	t.Run("When the HostedCluster disappears, it should return an error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		defer server.Close()
		err := waitForCLIFinalizerOnly(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example", 50*time.Millisecond, io.Discard)
		require.Error(t, err)
		require.Contains(t, err.Error(), "disappeared")
	})

	t.Run("When other finalizers remain past the timeout, it should return an error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hc := newAWSDeleteTestHC()
			hc.Finalizers = []string{"hypershift.openshift.io/finalizer", cliDestroyFinalizer}
			writeHostedClusterJSON(w, hc)
		}))
		defer server.Close()
		err := waitForCLIFinalizerOnly(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example", 20*time.Millisecond, io.Discard)
		require.Error(t, err)
		require.Contains(t, err.Error(), "aborting delete")
	})
}

func TestRunDelete(t *testing.T) {
	t.Run("When the proxy accepts DELETE, it should return nil", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodDelete {
				http.Error(w, "unexpected", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()
		err := runDelete(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example")
		require.NoError(t, err)
	})

	t.Run("When hosting-cluster is omitted, it should return an error", func(t *testing.T) {
		err := runDelete(context.Background(), &Options{Namespace: "clusters"}, "example")
		require.Error(t, err)
		require.Contains(t, err.Error(), "--hosting-cluster")
	})

	t.Run("When the proxy returns an error, it should include the status", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "cannot delete", http.StatusConflict)
		}))
		defer server.Close()
		err := runDelete(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example")
		require.Error(t, err)
		require.Contains(t, err.Error(), "409")
	})
}

func TestApplyHostedClusterInfra(t *testing.T) {
	t.Run("When flags are unset, it should copy infra id, region, and base domain", func(t *testing.T) {
		cmd := newAWSDeleteTestCommand()
		opts := &core.DestroyOptions{AWSPlatform: core.AWSPlatformDestroyOptions{Region: "us-east-1"}}
		applyHostedClusterInfra(cmd, opts, newAWSDeleteTestHC())
		require.Equal(t, "example-infra", opts.InfraID)
		require.Equal(t, "us-west-2", opts.AWSPlatform.Region)
		require.Equal(t, "example.com", opts.AWSPlatform.BaseDomain)
	})

	t.Run("When options or cluster are nil, it should return", func(t *testing.T) {
		applyHostedClusterInfra(nil, nil, nil)
	})

	t.Run("When base domain prefix is empty, it should set none", func(t *testing.T) {
		cmd := newAWSDeleteTestCommand()
		opts := &core.DestroyOptions{}
		hc := newAWSDeleteTestHC()
		hc.Spec.DNS.BaseDomainPrefix = ptr.To("")
		applyHostedClusterInfra(cmd, opts, hc)
		require.Equal(t, "none", opts.AWSPlatform.BaseDomainPrefix)
	})

	t.Run("When base domain prefix is set, it should copy it", func(t *testing.T) {
		cmd := newAWSDeleteTestCommand()
		opts := &core.DestroyOptions{}
		hc := newAWSDeleteTestHC()
		hc.Spec.DNS.BaseDomainPrefix = ptr.To("guest")
		applyHostedClusterInfra(cmd, opts, hc)
		require.Equal(t, "guest", opts.AWSPlatform.BaseDomainPrefix)
	})
}

func TestDeleteSubcommandForPlatform(t *testing.T) {
	t.Run("When the platform is AWS, it should name delete aws", func(t *testing.T) {
		require.Contains(t, deleteSubcommandForPlatform(hypershiftv1beta1.AWSPlatform), "delete aws")
	})
	t.Run("When the platform is KubeVirt, it should name delete kubevirt", func(t *testing.T) {
		require.Contains(t, deleteSubcommandForPlatform(hypershiftv1beta1.KubevirtPlatform), "delete kubevirt")
	})
	t.Run("When the platform is unknown, it should mention the platform", func(t *testing.T) {
		require.Contains(t, deleteSubcommandForPlatform(hypershiftv1beta1.NonePlatform), "None")
	})
}

func TestAddCLIFinalizer(t *testing.T) {
	t.Run("When the CLI finalizer is already present, it should not PATCH", func(t *testing.T) {
		called := false
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			called = true
			http.Error(w, "unexpected", http.StatusBadRequest)
		}))
		defer server.Close()
		hc := newAWSDeleteTestHC()
		hc.Finalizers = []string{cliDestroyFinalizer}
		err := addCLIFinalizer(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, hc)
		require.NoError(t, err)
		require.False(t, called)
	})

	t.Run("When the hosted cluster is nil, it should return an error", func(t *testing.T) {
		err := addCLIFinalizer(context.Background(), &Options{}, nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "nil")
	})

	t.Run("When the CLI finalizer is missing, it should PATCH add", func(t *testing.T) {
		var op, method string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			method = r.Method
			op = decodeFinalizersOperation(r)
			writeHostedClusterJSON(w, newAWSDeleteTestHC())
		}))
		defer server.Close()
		err := addCLIFinalizer(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, newAWSDeleteTestHC())
		require.NoError(t, err)
		require.Equal(t, http.MethodPatch, method)
		require.Equal(t, "add", op)
	})
}

func TestValidateDeleteAWSCredentials(t *testing.T) {
	t.Run("When no explicit credentials are provided, it should return an error", func(t *testing.T) {
		err := validateDeleteAWSCredentials(awsutil.AWSCredentialsOptions{})
		require.Error(t, err)
		require.Contains(t, err.Error(), "sts-creds")
		require.Contains(t, err.Error(), "role-arn")
	})

	t.Run("When only role-arn is provided without sts-creds, it should return an error", func(t *testing.T) {
		err := validateDeleteAWSCredentials(awsutil.AWSCredentialsOptions{
			RoleArn: "arn:aws:iam::123456789012:role/example",
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "sts-creds")
	})

	t.Run("When the sts-creds file is missing, it should return an error", func(t *testing.T) {
		err := validateDeleteAWSCredentials(awsutil.AWSCredentialsOptions{
			RoleArn:            "arn:aws:iam::123456789012:role/example",
			STSCredentialsFile: filepath.Join(t.TempDir(), "missing.json"),
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "sts-creds")
	})

	t.Run("When the sts-creds file is valid, it should return nil", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "sts.json")
		require.NoError(t, os.WriteFile(path, []byte(`{"Credentials":{"AccessKeyId":"A","SecretAccessKey":"B","SessionToken":"C","Expiration":"2099-01-01T00:00:00Z"}}`), 0o600))
		require.NoError(t, validateDeleteAWSCredentials(awsutil.AWSCredentialsOptions{
			RoleArn:            "arn:aws:iam::123456789012:role/example",
			STSCredentialsFile: path,
		}))
	})

	t.Run("When the sts-creds file is invalid JSON, it should return an error", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "sts.json")
		require.NoError(t, os.WriteFile(path, []byte(`{`), 0o600))
		err := validateDeleteAWSCredentials(awsutil.AWSCredentialsOptions{
			RoleArn:            "arn:aws:iam::123456789012:role/example",
			STSCredentialsFile: path,
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "invalid sts-creds")
	})
}

func TestHostedClusterAWSAccounts(t *testing.T) {
	t.Run("When the HostedCluster has roles in several accounts, it should return the unique accounts", func(t *testing.T) {
		hc := &hypershiftv1beta1.HostedCluster{}
		hc.Spec.Platform.AWS = &hypershiftv1beta1.AWSPlatformSpec{
			RolesRef: hypershiftv1beta1.AWSRolesRef{
				IngressARN:              "arn:aws:iam::123456789012:role/ingress",
				ControlPlaneOperatorARN: "arn:aws-us-gov:iam::123456789012:role/cpo",
				NetworkARN:              "arn:aws:iam::999999999999:role/network",
			},
		}
		require.Equal(t, []string{"123456789012", "999999999999"}, hostedClusterAWSAccounts(hc))
	})

	t.Run("When the HostedCluster has no AWS platform or roles, it should return no accounts", func(t *testing.T) {
		require.Empty(t, hostedClusterAWSAccounts(nil))
		require.Empty(t, hostedClusterAWSAccounts(&hypershiftv1beta1.HostedCluster{}))
		hc := &hypershiftv1beta1.HostedCluster{}
		hc.Spec.Platform.AWS = &hypershiftv1beta1.AWSPlatformSpec{}
		require.Empty(t, hostedClusterAWSAccounts(hc))
	})

	t.Run("When the roles are not full ARNs, it should return no accounts", func(t *testing.T) {
		hc := &hypershiftv1beta1.HostedCluster{}
		hc.Spec.Platform.AWS = &hypershiftv1beta1.AWSPlatformSpec{
			RolesRef: hypershiftv1beta1.AWSRolesRef{IngressARN: "ingress-role"},
		}
		require.Empty(t, hostedClusterAWSAccounts(hc))
	})
}

func TestVerifyDeleteAWSAccount(t *testing.T) {
	hc := &hypershiftv1beta1.HostedCluster{ObjectMeta: metav1.ObjectMeta{Name: "example"}}
	hc.Spec.Platform.AWS = &hypershiftv1beta1.AWSPlatformSpec{
		RolesRef: hypershiftv1beta1.AWSRolesRef{
			IngressARN: "arn:aws:iam::123456789012:role/ingress",
		},
	}

	t.Run("When the account matches a role account, it should return nil", func(t *testing.T) {
		require.NoError(t, verifyDeleteAWSAccount("123456789012", hc))
	})

	t.Run("When the account differs, it should return an error naming both accounts", func(t *testing.T) {
		err := verifyDeleteAWSAccount("111122223333", hc)
		require.Error(t, err)
		require.Contains(t, err.Error(), "111122223333")
		require.Contains(t, err.Error(), "123456789012")
		require.Contains(t, err.Error(), "wrong account")
	})

	t.Run("When the HostedCluster has no roles to compare, it should return nil", func(t *testing.T) {
		require.NoError(t, verifyDeleteAWSAccount("111122223333", &hypershiftv1beta1.HostedCluster{}))
	})
}

func TestDeleteHostedClusterForInfrastructureCleanup(t *testing.T) {
	t.Run("When the HostedCluster platform does not match, it should return an error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hc := newAWSDeleteTestHC()
			hc.Spec.Platform.Type = hypershiftv1beta1.KubevirtPlatform
			writeHostedClusterJSON(w, hc)
		}))
		defer server.Close()
		opts := &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}
		hc, err := getHostedClusterFromProxy(context.Background(), opts, "example")
		require.NoError(t, err)
		_, err = deleteHostedClusterForInfrastructureCleanup(context.Background(), opts, "example", hc, time.Second, hypershiftv1beta1.AWSPlatform, io.Discard)
		require.Error(t, err)
		require.Contains(t, err.Error(), "delete kubevirt")
	})
}

func TestConfirmHostedClusterUID(t *testing.T) {
	t.Run("When the UID matches, it should return nil", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeHostedClusterJSON(w, newAWSDeleteTestHC())
		}))
		defer server.Close()
		require.NoError(t, confirmHostedClusterUID(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example", "uid-example"))
	})

	t.Run("When the UID differs, it should return an error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hc := newAWSDeleteTestHC()
			hc.UID = "other"
			writeHostedClusterJSON(w, hc)
		}))
		defer server.Close()
		err := confirmHostedClusterUID(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example", "uid-example")
		require.Error(t, err)
		require.Contains(t, err.Error(), "UID changed")
	})
}

func TestDestroyAWSInfra(t *testing.T) {
	origInfra := runDestroyInfra
	origIAM := runDestroyIAM
	t.Cleanup(func() {
		runDestroyInfra = origInfra
		runDestroyIAM = origIAM
	})

	t.Run("When infra and IAM succeed, it should return nil", func(t *testing.T) {
		var infraID, iamID string
		runDestroyInfra = func(ctx context.Context, o *awsinfra.DestroyInfraOptions) error {
			infraID = o.InfraID
			require.Equal(t, "us-west-2", o.Region)
			require.Equal(t, "example.com", o.BaseDomain)
			return nil
		}
		runDestroyIAM = func(ctx context.Context, o *awsinfra.DestroyIAMOptions) error {
			iamID = o.InfraID
			require.Equal(t, "us-west-2", o.Region)
			return nil
		}
		err := destroyAWSInfra(context.Background(), &core.DestroyOptions{
			Name:    "example",
			InfraID: "example-infra",
			Log:     logr.Discard(),
			AWSPlatform: core.AWSPlatformDestroyOptions{
				Region:     "us-west-2",
				BaseDomain: "example.com",
			},
		})
		require.NoError(t, err)
		require.Equal(t, "example-infra", infraID)
		require.Equal(t, "example-infra", iamID)
	})

	t.Run("When PreserveIAM is set, it should skip IAM destroy", func(t *testing.T) {
		iamCalled := false
		runDestroyInfra = func(ctx context.Context, o *awsinfra.DestroyInfraOptions) error { return nil }
		runDestroyIAM = func(ctx context.Context, o *awsinfra.DestroyIAMOptions) error {
			iamCalled = true
			return nil
		}
		err := destroyAWSInfra(context.Background(), &core.DestroyOptions{
			Name:    "example",
			InfraID: "example-infra",
			Log:     logr.Discard(),
			AWSPlatform: core.AWSPlatformDestroyOptions{
				Region:      "us-west-2",
				PreserveIAM: true,
			},
		})
		require.NoError(t, err)
		require.False(t, iamCalled)
	})

	t.Run("When infra destroy fails, it should still attempt IAM destroy", func(t *testing.T) {
		iamCalled := false
		runDestroyInfra = func(ctx context.Context, o *awsinfra.DestroyInfraOptions) error {
			return fmt.Errorf("vpc in use")
		}
		runDestroyIAM = func(ctx context.Context, o *awsinfra.DestroyIAMOptions) error {
			iamCalled = true
			return fmt.Errorf("role missing")
		}
		err := destroyAWSInfra(context.Background(), &core.DestroyOptions{
			Name:    "example",
			InfraID: "example-infra",
			Log:     logr.Discard(),
			AWSPlatform: core.AWSPlatformDestroyOptions{
				Region: "us-west-2",
			},
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "vpc in use")
		require.Contains(t, err.Error(), "role missing")
		require.True(t, iamCalled)
	})
}
