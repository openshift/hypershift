package fromhub

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	hypershiftv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/cmd/cluster/core"
	"github.com/openshift/hypershift/support/supportedversion"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
)

func TestNewCommand(t *testing.T) {
	t.Run("When the from-hub command is built, it should expose create, edit, and delete for aws and kubevirt only", func(t *testing.T) {
		cmd := NewCommand()
		create, _, err := cmd.Find([]string{"create"})
		require.NoError(t, err)
		var names []string
		for _, child := range create.Commands() {
			names = append(names, child.Name())
		}
		require.ElementsMatch(t, []string{"aws", "kubevirt"}, names)

		edit, args, err := cmd.Find([]string{"edit"})
		require.NoError(t, err)
		require.Empty(t, args)
		require.Equal(t, "edit", edit.Name())

		delAWS, args, err := cmd.Find([]string{"delete", "aws"})
		require.NoError(t, err)
		require.Empty(t, args)
		require.Equal(t, "aws", delAWS.Name())

		delKV, args, err := cmd.Find([]string{"delete", "kubevirt"})
		require.NoError(t, err)
		require.Empty(t, args)
		require.Equal(t, "kubevirt", delKV.Name())
	})

	t.Run("When the from-hub command is built, it should not expose local-dev proxy flags", func(t *testing.T) {
		cmd := NewCommand()
		require.Nil(t, cmd.PersistentFlags().Lookup("proxy-url"))
		require.Nil(t, cmd.PersistentFlags().Lookup("as"))
		require.Nil(t, cmd.PersistentFlags().Lookup("as-group"))
	})
}

func TestNewCreateCommand(t *testing.T) {
	t.Run("When the create command is built, it should offer only aws and kubevirt", func(t *testing.T) {
		cmd := newCreateCommand(&Options{})
		var names []string
		for _, child := range cmd.Commands() {
			names = append(names, child.Name())
		}
		require.ElementsMatch(t, []string{"aws", "kubevirt"}, names)
	})
}

func TestNewCreateAWSCommand(t *testing.T) {
	t.Run("When the aws create command is built, it should register OIDC S3 bucket and region flags", func(t *testing.T) {
		cmd := newCreateAWSCommand(&Options{}, core.DefaultOptions())
		require.NotNil(t, cmd.Flags().Lookup("oidc-storage-provider-s3-bucket-name"))
		require.NotNil(t, cmd.Flags().Lookup("oidc-storage-provider-s3-region"))
	})

	t.Run("When --hosting-cluster is omitted, it should fail before credential validation", func(t *testing.T) {
		cmd := newCreateAWSCommand(&Options{}, core.DefaultOptions())
		cmd.SetArgs([]string{})
		err := cmd.Execute()
		require.Error(t, err)
		require.Contains(t, err.Error(), "--hosting-cluster")
		require.NotContains(t, err.Error(), "sts-creds")
		require.NotContains(t, err.Error(), "oidc-storage-provider")
		require.NotContains(t, err.Error(), "render resources")
	})

	t.Run("When --sts-creds and --role-arn are omitted, it should fail before rendering", func(t *testing.T) {
		cmd := newCreateAWSCommand(&Options{HostingCluster: "local-cluster"}, core.DefaultOptions())
		cmd.SetArgs([]string{
			"--oidc-storage-provider-s3-bucket-name", "hypershift-oidc-bucket",
			"--oidc-storage-provider-s3-region", "us-east-1",
		})
		err := cmd.Execute()
		require.Error(t, err)
		require.Contains(t, err.Error(), "sts-creds")
		require.Contains(t, err.Error(), "role-arn")
		require.NotContains(t, err.Error(), "render resources")
	})

	t.Run("When OIDC S3 flags are omitted, it should fail before rendering", func(t *testing.T) {
		cmd := newCreateAWSCommand(&Options{HostingCluster: "local-cluster"}, core.DefaultOptions())
		cmd.SetArgs([]string{
			"--sts-creds", "sts.json",
			"--role-arn", "arn:aws:iam::123456789012:role/my-role",
		})
		err := cmd.Execute()
		require.Error(t, err)
		require.Contains(t, err.Error(), "--oidc-storage-provider-s3-bucket-name")
		require.Contains(t, err.Error(), "--oidc-storage-provider-s3-region")
		require.NotContains(t, err.Error(), "render resources")
	})
}

func TestNewCreateKubevirtCommand(t *testing.T) {
	t.Run("When --hosting-cluster is omitted, it should fail before rendering", func(t *testing.T) {
		cmd := newCreateKubevirtCommand(&Options{Namespace: "clusters"}, core.DefaultOptions())
		cmd.SetArgs([]string{})
		err := cmd.Execute()
		require.Error(t, err)
		require.Contains(t, err.Error(), "--hosting-cluster")
		require.NotContains(t, err.Error(), "render resources")
	})
}

func TestRequireHostingCluster(t *testing.T) {
	t.Run("When hosting cluster is set, it should return nil", func(t *testing.T) {
		require.NoError(t, requireHostingCluster(&Options{HostingCluster: "local-cluster"}))
	})

	t.Run("When hosting cluster is empty, it should return an error", func(t *testing.T) {
		err := requireHostingCluster(&Options{})
		require.Error(t, err)
		require.Contains(t, err.Error(), "--hosting-cluster")
	})

	t.Run("When hosting cluster is whitespace, it should return an error", func(t *testing.T) {
		err := requireHostingCluster(&Options{HostingCluster: "  "})
		require.Error(t, err)
		require.Contains(t, err.Error(), "--hosting-cluster")
	})

	t.Run("When options are nil, it should return an error", func(t *testing.T) {
		err := requireHostingCluster(nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "--hosting-cluster")
	})
}

func TestRequireAWSOIDCS3Flags(t *testing.T) {
	t.Run("When bucket and region are set, it should return nil", func(t *testing.T) {
		require.NoError(t, requireAWSOIDCS3Flags("hypershift-oidc-bucket", "us-east-1"))
	})

	t.Run("When bucket is empty, it should return an error naming the bucket flag", func(t *testing.T) {
		err := requireAWSOIDCS3Flags("", "us-east-1")
		require.Error(t, err)
		require.Contains(t, err.Error(), "--oidc-storage-provider-s3-bucket-name")
		require.NotContains(t, err.Error(), "--oidc-storage-provider-s3-region")
	})

	t.Run("When region is empty, it should return an error naming the region flag", func(t *testing.T) {
		err := requireAWSOIDCS3Flags("hypershift-oidc-bucket", "")
		require.Error(t, err)
		require.Contains(t, err.Error(), "--oidc-storage-provider-s3-region")
		require.NotContains(t, err.Error(), "--oidc-storage-provider-s3-bucket-name")
	})

	t.Run("When bucket and region are whitespace, it should return an error naming both flags", func(t *testing.T) {
		err := requireAWSOIDCS3Flags("  ", "\t")
		require.Error(t, err)
		require.Contains(t, err.Error(), "--oidc-storage-provider-s3-bucket-name")
		require.Contains(t, err.Error(), "--oidc-storage-provider-s3-region")
	})
}

func TestBindCoreCreateFlags(t *testing.T) {
	t.Run("When core flags are bound, it should show allow-listed flags and hide flags outside the allow-list", func(t *testing.T) {
		flags := pflag.NewFlagSet("create", pflag.ContinueOnError)
		bindCoreCreateFlags(core.DefaultOptions(), flags)

		for _, name := range []string{"name", "pull-secret", "base-domain", "version-check", "release-stream"} {
			flag := flags.Lookup(name)
			require.NotNil(t, flag, name)
			require.False(t, flag.Hidden, name)
		}
		for _, name := range []string{"wait", "timeout", "render", "render-into", "render-sensitive", "kubeconfig"} {
			flag := flags.Lookup(name)
			require.NotNil(t, flag, name)
			require.True(t, flag.Hidden, name)
		}
		require.Nil(t, flags.Lookup("namespace"))

		flags.VisitAll(func(f *pflag.Flag) {
			_, supported := supportedCoreFlags[f.Name]
			if supported {
				require.False(t, f.Hidden, f.Name)
				return
			}
			require.True(t, f.Hidden, f.Name)
		})
	})
}

func TestRejectDisallowedCoreFlags(t *testing.T) {
	newCmd := func() (*cobra.Command, *core.RawCreateOptions) {
		opts := core.DefaultOptions()
		cmd := &cobra.Command{Use: "aws"}
		bindCoreCreateFlags(opts, cmd.Flags())
		return cmd, opts
	}

	t.Run("When --wait is set, it should return an error naming the flag", func(t *testing.T) {
		cmd, _ := newCmd()
		require.NoError(t, cmd.ParseFlags([]string{"--base-domain", "example.com", "--wait"}))
		err := rejectDisallowedCoreFlags(cmd)
		require.Error(t, err)
		require.Contains(t, err.Error(), "--wait")
	})

	t.Run("When --kubeconfig is set, it should return an error naming the flag", func(t *testing.T) {
		cmd, _ := newCmd()
		require.NoError(t, cmd.ParseFlags([]string{"--base-domain", "example.com", "--kubeconfig", "/tmp/hub.kubeconfig"}))
		err := rejectDisallowedCoreFlags(cmd)
		require.Error(t, err)
		require.Contains(t, err.Error(), "--kubeconfig")
	})

	t.Run("When --version-check is set, it should stay on the allow-list", func(t *testing.T) {
		cmd, opts := newCmd()
		require.NoError(t, cmd.ParseFlags([]string{"--base-domain", "example.com", "--version-check"}))
		require.NoError(t, rejectDisallowedCoreFlags(cmd))
		require.True(t, opts.VersionCheck)
	})
}

func TestHideFlags(t *testing.T) {
	t.Run("When hideFlags runs, it should hide --secret-creds", func(t *testing.T) {
		flags := pflag.NewFlagSet("aws", pflag.ContinueOnError)
		flags.String("secret-creds", "", "")

		hideFlags(flags, awsUnsupportedFlags)

		flag := flags.Lookup("secret-creds")
		require.NotNil(t, flag)
		require.True(t, flag.Hidden)
	})
}

func TestRejectFlags(t *testing.T) {
	t.Run("When --secret-creds is not set, it should return nil", func(t *testing.T) {
		cmd := &cobra.Command{Use: "aws"}
		cmd.Flags().String("secret-creds", "", "")

		require.NoError(t, rejectFlags(cmd, awsUnsupportedFlags))
	})

	t.Run("When --secret-creds is explicitly set, it should return an error naming the flag", func(t *testing.T) {
		cmd := &cobra.Command{Use: "aws"}
		cmd.Flags().String("secret-creds", "", "")
		require.NoError(t, cmd.Flags().Set("secret-creds", "my-creds-secret"))

		err := rejectFlags(cmd, awsUnsupportedFlags)
		require.Error(t, err)
		require.Contains(t, err.Error(), "--secret-creds")
	})

	t.Run("When an unsupported flag is not registered, it should return nil", func(t *testing.T) {
		cmd := &cobra.Command{Use: "test"}
		require.NoError(t, rejectFlags(cmd, awsUnsupportedFlags))
	})
}

func TestPrepareCoreCreate(t *testing.T) {
	t.Run("When no version flags are set, it should force render mode and copy namespace without calling the proxy", func(t *testing.T) {
		requests := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests++
		}))
		defer server.Close()

		coreOpts := core.DefaultOptions()
		coreOpts.VersionCheck = false
		coreOpts.ReleaseStream = ""
		hubOpts := &Options{Namespace: "guest-clusters", HostingCluster: "local-cluster", testProxyURL: server.URL}

		require.NoError(t, prepareCoreCreate(context.Background(), hubOpts, coreOpts))
		require.Equal(t, 0, requests)
		require.False(t, coreOpts.VersionCheck)
		require.Empty(t, coreOpts.ReleaseStream)
		require.Equal(t, "guest-clusters", coreOpts.Namespace)
		require.True(t, coreOpts.Render)
		require.True(t, coreOpts.RenderSensitive)
	})

	t.Run("When --version-check is set and the proxy is unavailable, it should return an error and disable the core check", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "metadata unavailable", http.StatusServiceUnavailable)
		}))
		server.Close()

		coreOpts := core.DefaultOptions()
		coreOpts.VersionCheck = true
		coreOpts.ReleaseStream = "4-stable-multi"
		hubOpts := &Options{Namespace: "clusters", HostingCluster: "local-cluster", testProxyURL: server.URL}

		err := prepareCoreCreate(context.Background(), hubOpts, coreOpts)
		require.Error(t, err)
		require.Contains(t, err.Error(), "proxy")
		require.False(t, coreOpts.VersionCheck)
		require.Empty(t, coreOpts.ReleaseStream)
		require.Empty(t, coreOpts.ReleaseImage)
	})

	t.Run("When the hosting operator version differs, it should return a version mismatch", func(t *testing.T) {
		var gotPath, gotHosting string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			gotHosting = r.URL.Query().Get("hostingCluster")
			_, _ = w.Write([]byte(`{"serverVersion":"not-this-cli","supportedVersions":["4.18"]}`))
		}))
		defer server.Close()

		coreOpts := core.DefaultOptions()
		coreOpts.VersionCheck = true
		hubOpts := &Options{Namespace: "clusters", HostingCluster: "local-cluster", testProxyURL: server.URL}

		err := prepareCoreCreate(context.Background(), hubOpts, coreOpts)
		require.Equal(t, "/apis/hcp.ocm.io/v1alpha1/namespaces/clusters/version", gotPath)
		require.Equal(t, "local-cluster", gotHosting)
		require.Error(t, err)
		require.Contains(t, err.Error(), "version mismatch")
		require.Contains(t, err.Error(), supportedversion.GetRevision())
		require.False(t, coreOpts.VersionCheck)
	})

	t.Run("When --release-stream is set, it should resolve the image from hosting supported versions and clear the stream", func(t *testing.T) {
		orig := lookupReleasePullSpec
		t.Cleanup(func() { lookupReleasePullSpec = orig })
		lookupReleasePullSpec = func(ctx context.Context, stream string, c client.Client) (string, error) {
			require.Equal(t, "4-stable-multi", stream)
			return "quay.io/openshift-release-dev/ocp-release:4.18.10-x86_64", nil
		}

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"serverVersion":"ignored","supportedVersions":{"versions":["4.18"]}}`))
		}))
		defer server.Close()

		coreOpts := core.DefaultOptions()
		coreOpts.ReleaseStream = "4-stable-multi"
		hubOpts := &Options{Namespace: "clusters", HostingCluster: "local-cluster", testProxyURL: server.URL}

		require.NoError(t, prepareCoreCreate(context.Background(), hubOpts, coreOpts))
		require.Empty(t, coreOpts.ReleaseStream)
		require.Equal(t, "quay.io/openshift-release-dev/ocp-release:4.18.10-x86_64", coreOpts.ReleaseImage)
		require.False(t, coreOpts.VersionCheck)
		require.True(t, coreOpts.Render)
	})

	t.Run("When --release-image is already set, it should clear --release-stream without calling the proxy", func(t *testing.T) {
		requests := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests++
		}))
		defer server.Close()

		coreOpts := core.DefaultOptions()
		coreOpts.ReleaseImage = "quay.io/openshift-release-dev/ocp-release:4.18.10-x86_64"
		coreOpts.ReleaseStream = "4-stable-multi"
		hubOpts := &Options{Namespace: "clusters", HostingCluster: "local-cluster", testProxyURL: server.URL}

		require.NoError(t, prepareCoreCreate(context.Background(), hubOpts, coreOpts))
		require.Equal(t, 0, requests)
		require.Empty(t, coreOpts.ReleaseStream)
		require.Equal(t, "quay.io/openshift-release-dev/ocp-release:4.18.10-x86_64", coreOpts.ReleaseImage)
	})

	t.Run("When options are nil, it should return an error", func(t *testing.T) {
		err := prepareCoreCreate(context.Background(), nil, nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "from-hub create options")
	})

	t.Run("When --version-check is set and serverVersion is missing, it should return an error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"supportedVersions":["4.18"]}`))
		}))
		defer server.Close()
		coreOpts := core.DefaultOptions()
		coreOpts.VersionCheck = true
		err := prepareCoreCreate(context.Background(), &Options{
			Namespace:      "clusters",
			HostingCluster: "local-cluster",
			testProxyURL:   server.URL,
		}, coreOpts)
		require.Error(t, err)
		require.Contains(t, err.Error(), "serverVersion")
	})

	t.Run("When --version-check matches the CLI, it should succeed without resolving a stream", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"serverVersion":"` + supportedversion.GetRevision() + `","supportedVersions":["4.18"]}`))
		}))
		defer server.Close()
		coreOpts := core.DefaultOptions()
		coreOpts.VersionCheck = true
		coreOpts.ReleaseStream = ""
		require.NoError(t, prepareCoreCreate(context.Background(), &Options{
			Namespace:      "clusters",
			HostingCluster: "local-cluster",
			testProxyURL:   server.URL,
		}, coreOpts))
		require.False(t, coreOpts.VersionCheck)
		require.Empty(t, coreOpts.ReleaseImage)
	})

	t.Run("When the stream resolver returns an empty pull spec, it should return an error", func(t *testing.T) {
		orig := lookupReleasePullSpec
		t.Cleanup(func() { lookupReleasePullSpec = orig })
		lookupReleasePullSpec = func(ctx context.Context, stream string, c client.Client) (string, error) {
			return "", nil
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"serverVersion":"ignored","supportedVersions":["4.18"]}`))
		}))
		defer server.Close()
		coreOpts := core.DefaultOptions()
		coreOpts.ReleaseStream = "4-stable-multi"
		err := prepareCoreCreate(context.Background(), &Options{
			Namespace:      "clusters",
			HostingCluster: "local-cluster",
			testProxyURL:   server.URL,
		}, coreOpts)
		require.Error(t, err)
		require.Contains(t, err.Error(), "empty pull spec")
	})

	t.Run("When the stream resolver fails, it should wrap the error", func(t *testing.T) {
		orig := lookupReleasePullSpec
		t.Cleanup(func() { lookupReleasePullSpec = orig })
		lookupReleasePullSpec = func(ctx context.Context, stream string, c client.Client) (string, error) {
			return "", os.ErrNotExist
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"serverVersion":"ignored","supportedVersions":["4.18"]}`))
		}))
		defer server.Close()
		coreOpts := core.DefaultOptions()
		coreOpts.ReleaseStream = "4-stable-multi"
		err := prepareCoreCreate(context.Background(), &Options{
			Namespace:      "clusters",
			HostingCluster: "local-cluster",
			testProxyURL:   server.URL,
		}, coreOpts)
		require.Error(t, err)
		require.Contains(t, err.Error(), "failed to resolve --release-stream")
	})
}

func TestCreateNamespace(t *testing.T) {
	t.Run("When the rendered namespace matches --namespace, it should return that namespace", func(t *testing.T) {
		ns, err := createNamespace(&Options{Namespace: "clusters"}, "clusters")
		require.NoError(t, err)
		require.Equal(t, "clusters", ns)
	})

	t.Run("When the rendered namespace differs from --namespace, it should return an error", func(t *testing.T) {
		_, err := createNamespace(&Options{Namespace: "clusters"}, "other")
		require.Error(t, err)
		require.Contains(t, err.Error(), "--namespace")
	})

	t.Run("When options are missing namespace, it should return an error", func(t *testing.T) {
		_, err := createNamespace(nil, "clusters")
		require.Error(t, err)
		require.Contains(t, err.Error(), "--namespace")
	})
}

func TestBuildRequestFromFile(t *testing.T) {
	t.Run("When the render contains a Role and a ConfigMap, it should keep them as ExtraObjects", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "render.yaml")
		body := []byte(`apiVersion: hypershift.openshift.io/v1beta1
kind: HostedCluster
metadata:
  name: example
  namespace: clusters
spec: {}
---
apiVersion: v1
kind: Secret
metadata:
  name: pull-secret
  namespace: clusters
type: Opaque
data:
  .dockerconfigjson: e30=
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: user-ca-bundle
  namespace: clusters
data:
  ca-bundle.crt: test
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: capi-provider-role
  namespace: clusters
rules: []
`)
		require.NoError(t, os.WriteFile(path, body, 0o600))

		req, err := buildRequestFromFile(path)
		require.NoError(t, err)
		require.NotNil(t, req.HostedCluster)
		require.Equal(t, "example", req.HostedCluster.Name)
		require.Len(t, req.Secrets, 1)
		require.Len(t, req.ExtraObjects, 2)

		var kinds []string
		for _, extra := range req.ExtraObjects {
			obj := map[string]any{}
			require.NoError(t, yaml.Unmarshal(extra.Raw, &obj))
			kind, _ := obj["kind"].(string)
			kinds = append(kinds, kind)
		}
		require.ElementsMatch(t, []string{"ConfigMap", "Role"}, kinds)
	})

	t.Run("When a rendered document is missing kind, it should return an error", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "render.yaml")
		body := []byte(`apiVersion: hypershift.openshift.io/v1beta1
kind: HostedCluster
metadata:
  name: example
  namespace: clusters
spec: {}
---
apiVersion: v1
metadata:
  name: pull-secret
  namespace: clusters
`)
		require.NoError(t, os.WriteFile(path, body, 0o600))
		_, err := buildRequestFromFile(path)
		require.Error(t, err)
		require.Contains(t, err.Error(), "missing kind")
	})

	t.Run("When a rendered document is invalid YAML, it should return an error", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "render.yaml")
		body := []byte(`apiVersion: hypershift.openshift.io/v1beta1
kind: HostedCluster
metadata:
  name: example
---
{ [ invalid yaml
`)
		require.NoError(t, os.WriteFile(path, body, 0o600))
		_, err := buildRequestFromFile(path)
		require.Error(t, err)
		require.Contains(t, err.Error(), "parse rendered YAML document")
	})

	t.Run("When the render has no HostedCluster, it should return an error", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "render.yaml")
		body := []byte(`apiVersion: v1
kind: Secret
metadata:
  name: pull-secret
  namespace: clusters
type: Opaque
data:
  .dockerconfigjson: e30=
`)
		require.NoError(t, os.WriteFile(path, body, 0o600))
		_, err := buildRequestFromFile(path)
		require.Error(t, err)
		require.Contains(t, err.Error(), "no HostedCluster")
	})

	t.Run("When the render has no Secrets, it should return an error", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "render.yaml")
		body := []byte(`apiVersion: hypershift.openshift.io/v1beta1
kind: HostedCluster
metadata:
  name: example
  namespace: clusters
spec: {}
`)
		require.NoError(t, os.WriteFile(path, body, 0o600))
		_, err := buildRequestFromFile(path)
		require.Error(t, err)
		require.Contains(t, err.Error(), "no Secrets")
	})

	t.Run("When the file cannot be read, it should return an error", func(t *testing.T) {
		_, err := buildRequestFromFile(filepath.Join(t.TempDir(), "missing.yaml"))
		require.Error(t, err)
		require.Contains(t, err.Error(), "read")
	})
}

func TestStampFromHubLabels(t *testing.T) {
	t.Run("When ExtraObjects are present, it should label Role and ConfigMap with the from-hub labels", func(t *testing.T) {
		role, err := yaml.YAMLToJSON([]byte("apiVersion: rbac.authorization.k8s.io/v1\nkind: Role\nmetadata:\n  name: capi-provider-role\n  namespace: clusters\n"))
		require.NoError(t, err)
		configMap, err := yaml.YAMLToJSON([]byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: user-ca-bundle\n  namespace: clusters\n"))
		require.NoError(t, err)

		req := CreateRequest{
			HostedCluster: &hypershiftv1beta1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "clusters"},
			},
			Secrets: []corev1.Secret{{
				ObjectMeta: metav1.ObjectMeta{Name: "pull-secret", Namespace: "clusters"},
			}},
			ExtraObjects: []runtime.RawExtension{{Raw: role}, {Raw: configMap}},
		}
		require.NoError(t, stampFromHubLabels(&req))

		require.Equal(t, LabelFromHubCLIValue, req.HostedCluster.Labels[LabelFromHubCLI])
		require.Equal(t, "example", req.HostedCluster.Labels[LabelHostedCluster])
		require.Equal(t, LabelFromHubCLIValue, req.Secrets[0].Labels[LabelFromHubCLI])

		for _, extra := range req.ExtraObjects {
			obj := map[string]any{}
			require.NoError(t, yaml.Unmarshal(extra.Raw, &obj))
			metadata, _ := obj["metadata"].(map[string]any)
			labels, _ := metadata["labels"].(map[string]any)
			require.Equal(t, LabelFromHubCLIValue, labels[LabelFromHubCLI])
			require.Equal(t, "example", labels[LabelHostedCluster])
		}
	})

	t.Run("When an ExtraObject is not valid JSON, it should return an error", func(t *testing.T) {
		req := CreateRequest{
			HostedCluster: &hypershiftv1beta1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "clusters"},
			},
			ExtraObjects: []runtime.RawExtension{{Raw: []byte("not-json")}},
		}
		err := stampFromHubLabels(&req)
		require.Error(t, err)
		require.Contains(t, err.Error(), "label extra object")
	})

	t.Run("When the request is nil, it should return an error", func(t *testing.T) {
		err := stampFromHubLabels(nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "create request is nil")
	})
}

func TestResolveReleaseImageForStream(t *testing.T) {
	t.Run("When the hosting cluster advertises no supported versions, it should return an error", func(t *testing.T) {
		_, err := resolveReleaseImageForStream(context.Background(), "4-stable-multi", nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "supported")
	})

	t.Run("When the release stream is empty, it should return an error", func(t *testing.T) {
		_, err := resolveReleaseImageForStream(context.Background(), "", []string{"4.18"})
		require.Error(t, err)
	})

	t.Run("When lookup returns a pull spec, it should return that spec", func(t *testing.T) {
		orig := lookupReleasePullSpec
		t.Cleanup(func() { lookupReleasePullSpec = orig })
		lookupReleasePullSpec = func(ctx context.Context, stream string, c client.Client) (string, error) {
			require.Equal(t, "4-stable-multi", stream)
			require.NotNil(t, c)
			return "quay.io/openshift-release-dev/ocp-release:4.18.10-multi", nil
		}
		got, err := resolveReleaseImageForStream(context.Background(), "4-stable-multi", []string{"4.18"})
		require.NoError(t, err)
		require.Equal(t, "quay.io/openshift-release-dev/ocp-release:4.18.10-multi", got)
	})

	t.Run("When lookup returns an empty pull spec, it should return an error", func(t *testing.T) {
		orig := lookupReleasePullSpec
		t.Cleanup(func() { lookupReleasePullSpec = orig })
		lookupReleasePullSpec = func(ctx context.Context, stream string, c client.Client) (string, error) {
			return "", nil
		}
		_, err := resolveReleaseImageForStream(context.Background(), "4-stable-multi", []string{"4.18"})
		require.Error(t, err)
		require.Contains(t, err.Error(), "empty pull spec")
	})

	t.Run("When lookup fails, it should return that error", func(t *testing.T) {
		orig := lookupReleasePullSpec
		t.Cleanup(func() { lookupReleasePullSpec = orig })
		lookupReleasePullSpec = func(ctx context.Context, stream string, c client.Client) (string, error) {
			return "", os.ErrNotExist
		}
		_, err := resolveReleaseImageForStream(context.Background(), "4-stable-multi", []string{"4.18"})
		require.Error(t, err)
		require.ErrorIs(t, err, os.ErrNotExist)
	})
}

func TestPostToProxy(t *testing.T) {
	t.Run("When the proxy returns 201, it should print the created cluster", func(t *testing.T) {
		var method string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			method = r.Method
			w.WriteHeader(http.StatusCreated)
		}))
		defer server.Close()
		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetContext(context.Background())
		cmd.SetOut(&out)
		err := postToProxy(cmd, &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, CreateRequest{HostedCluster: &hypershiftv1beta1.HostedCluster{ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "clusters"}}})
		require.NoError(t, err)
		require.Equal(t, http.MethodPost, method)
		require.Contains(t, out.String(), "example")
	})

	t.Run("When the proxy returns 201, the POST body should include rendered resources without a Namespace", func(t *testing.T) {
		var body CreateRequest
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			w.WriteHeader(http.StatusCreated)
		}))
		defer server.Close()
		cmd := &cobra.Command{}
		cmd.SetContext(context.Background())
		req := CreateRequest{
			HostedCluster: &hypershiftv1beta1.HostedCluster{ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "clusters"}},
			NodePools: []*hypershiftv1beta1.NodePool{{
				ObjectMeta: metav1.ObjectMeta{Name: "example-workers", Namespace: "clusters"},
				Spec:       hypershiftv1beta1.NodePoolSpec{ClusterName: "example"},
			}},
			Secrets: []corev1.Secret{{ObjectMeta: metav1.ObjectMeta{Name: "pull", Namespace: "clusters"}}},
		}
		require.NoError(t, stampFromHubLabels(&req))
		err := postToProxy(cmd, &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, req)
		require.NoError(t, err)
		require.NotNil(t, body.HostedCluster)
		require.Equal(t, "example", body.HostedCluster.Name)
		require.Len(t, body.NodePools, 1)
		require.Equal(t, "example-workers", body.NodePools[0].Name)
		require.Len(t, body.Secrets, 1)
		require.Equal(t, LabelFromHubCLIValue, body.HostedCluster.Labels[LabelFromHubCLI])
	})

	t.Run("When the proxy returns an error, it should include the status", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "already exists", http.StatusConflict)
		}))
		defer server.Close()
		cmd := &cobra.Command{}
		cmd.SetContext(context.Background())
		err := postToProxy(cmd, &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, CreateRequest{HostedCluster: &hypershiftv1beta1.HostedCluster{ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "clusters"}}})
		require.Error(t, err)
		require.Contains(t, err.Error(), "409")
	})

	t.Run("When the proxy is unreachable, it should report that the outcome could not be determined", func(t *testing.T) {
		cmd := &cobra.Command{}
		cmd.SetContext(context.Background())
		err := postToProxy(cmd, &Options{
			testProxyURL:   "http://127.0.0.1:1",
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, CreateRequest{HostedCluster: &hypershiftv1beta1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "clusters"},
			Spec:       hypershiftv1beta1.HostedClusterSpec{InfraID: "infra-abc"},
		}})
		require.Error(t, err)
		require.Contains(t, err.Error(), "could not be determined")
		require.NotContains(t, err.Error(), "destroy")
	})

	t.Run("When the POST fails but the HostedCluster was created, it should not recommend destroying infrastructure", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodPost:
				// The POST reaches the proxy but the response is lost.
				writeHostedClusterJSON(w, &hypershiftv1beta1.HostedCluster{
					ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "clusters"},
					Spec:       hypershiftv1beta1.HostedClusterSpec{InfraID: "infra-abc"},
				})
				panic(http.ErrAbortHandler)
			default:
				writeHostedClusterJSON(w, &hypershiftv1beta1.HostedCluster{
					ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "clusters"},
					Spec:       hypershiftv1beta1.HostedClusterSpec{InfraID: "infra-abc"},
				})
			}
		}))
		defer server.Close()
		cmd := &cobra.Command{}
		cmd.SetContext(context.Background())
		err := postToProxy(cmd, &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, CreateRequest{HostedCluster: &hypershiftv1beta1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "clusters"},
			Spec:       hypershiftv1beta1.HostedClusterSpec{InfraID: "infra-abc"},
		}})
		require.Error(t, err)
		require.Contains(t, err.Error(), "already exists")
		require.Contains(t, err.Error(), "hcp from-hub delete")
		require.NotContains(t, err.Error(), "destroy it")
	})

	t.Run("When the POST fails and the HostedCluster was not created, it should say it is safe to retry", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodPost:
				panic(http.ErrAbortHandler)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()
		cmd := &cobra.Command{}
		cmd.SetContext(context.Background())
		err := postToProxy(cmd, &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, CreateRequest{HostedCluster: &hypershiftv1beta1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "clusters"},
			Spec:       hypershiftv1beta1.HostedClusterSpec{InfraID: "infra-abc"},
		}})
		require.Error(t, err)
		require.Contains(t, err.Error(), "safe to retry")
	})

	t.Run("When the proxy reports a partial creation with warnings, it should fail and name the missing pools", func(t *testing.T) {
		var out, errOut bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetContext(context.Background())
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"hostedCluster": map[string]any{"metadata": map[string]any{"name": "example", "namespace": "clusters"}},
				"nodePools": []map[string]any{{
					"apiVersion": "hypershift.openshift.io/v1beta1",
					"kind":       "NodePool",
					"metadata":   map[string]any{"name": "example-workers", "namespace": "clusters"},
				}},
				"warnings": []string{`NodePool "example-extra" creation failed: quota exceeded`},
			})
		}))
		defer server.Close()
		err := postToProxy(cmd, &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, CreateRequest{
			HostedCluster: &hypershiftv1beta1.HostedCluster{ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "clusters"}},
			NodePools: []*hypershiftv1beta1.NodePool{
				{ObjectMeta: metav1.ObjectMeta{Name: "example-workers", Namespace: "clusters"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "example-extra", Namespace: "clusters"}},
			},
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "example-extra")
		require.Contains(t, err.Error(), "not created")
		require.Contains(t, errOut.String(), "quota exceeded")
	})

	t.Run("When the proxy creates all requested NodePools without warnings, it should succeed", func(t *testing.T) {
		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetContext(context.Background())
		cmd.SetOut(&out)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"hostedCluster": map[string]any{"metadata": map[string]any{"name": "example", "namespace": "clusters"}},
				"nodePools": []map[string]any{{
					"apiVersion": "hypershift.openshift.io/v1beta1",
					"kind":       "NodePool",
					"metadata":   map[string]any{"name": "example-workers", "namespace": "clusters"},
				}},
			})
		}))
		defer server.Close()
		err := postToProxy(cmd, &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, CreateRequest{
			HostedCluster: &hypershiftv1beta1.HostedCluster{ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "clusters"}},
			NodePools: []*hypershiftv1beta1.NodePool{
				{ObjectMeta: metav1.ObjectMeta{Name: "example-workers", Namespace: "clusters"}},
			},
		})
		require.NoError(t, err)
		require.Contains(t, out.String(), "created on local-cluster")
	})
}

func TestEnsureHostedClusterAbsent(t *testing.T) {
	t.Run("When the proxy reports an existing HostedCluster, it should return an error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"hostedCluster": map[string]any{
					"metadata": map[string]any{"name": "example", "namespace": "clusters"},
				},
			})
		}))
		defer server.Close()
		err := ensureHostedClusterAbsent(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example")
		require.Error(t, err)
		require.Contains(t, err.Error(), "already exists")
	})

	t.Run("When the proxy reports 404, it should succeed", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		defer server.Close()
		err := ensureHostedClusterAbsent(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example")
		require.NoError(t, err)
	})
}

func TestSplitYAMLDocs(t *testing.T) {
	t.Run("When documents are separated by ---, it should keep indented content", func(t *testing.T) {
		docs, err := splitYAMLDocs([]byte("kind: HostedCluster\n---\n  kind: NodePool\n"))
		require.NoError(t, err)
		require.Len(t, docs, 2)
		require.Contains(t, string(docs[0]), "HostedCluster")
		require.Contains(t, string(docs[1]), "NodePool")
	})

	t.Run("When input is empty, it should return no documents", func(t *testing.T) {
		docs, err := splitYAMLDocs(nil)
		require.NoError(t, err)
		require.Empty(t, docs)
	})

	t.Run("When a document separator is invalid, it should return an error", func(t *testing.T) {
		_, err := splitYAMLDocs([]byte("kind: HostedCluster\n---oops\nkind: NodePool\n"))
		require.Error(t, err)
		require.Contains(t, err.Error(), "parse YAML document")
	})
}

func TestIsCommentOnlyYAMLDoc(t *testing.T) {
	t.Run("When a document is comment-only, it should return true", func(t *testing.T) {
		require.True(t, isCommentOnlyYAMLDoc([]byte("# header\n# more\n")))
		require.False(t, isCommentOnlyYAMLDoc([]byte("# header\nkind: HostedCluster\n")))
	})
}

func TestStripLeadingYAMLCommentLines(t *testing.T) {
	t.Run("When a document has leading comments, it should remove them", func(t *testing.T) {
		got := stripLeadingYAMLCommentLines([]byte("# header\nkind: HostedCluster\n"))
		require.Equal(t, "kind: HostedCluster\n", string(got))
	})
}

func TestSplitYAMLDocsForEdit(t *testing.T) {
	t.Run("When comment-only docs are present, it should skip them", func(t *testing.T) {
		docs, err := splitYAMLDocsForEdit([]byte("# Edit below.\n---\nkind: HostedCluster\n"))
		require.NoError(t, err)
		require.Len(t, docs, 1)
		require.Contains(t, string(docs[0]), "HostedCluster")
	})

	t.Run("When a document separator is invalid, it should return an error", func(t *testing.T) {
		_, err := splitYAMLDocsForEdit([]byte(`apiVersion: hypershift.openshift.io/v1beta1
kind: HostedCluster
metadata:
  name: example
  namespace: clusters
---oops
kind: NodePool
`))
		require.Error(t, err)
		require.Contains(t, err.Error(), "parse YAML document")
	})
}

func TestCreateRecoverySuffix(t *testing.T) {
	req := CreateRequest{HostedCluster: &hypershiftv1beta1.HostedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "clusters"},
		Spec:       hypershiftv1beta1.HostedClusterSpec{InfraID: "infra-abc"},
	}}

	t.Run("When the request has no HostedCluster, it should return no suffix", func(t *testing.T) {
		require.Empty(t, createRecoverySuffix(context.Background(), &Options{}, CreateRequest{}))
	})

	t.Run("When the HostedCluster is not found, it should say it is safe to retry", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		defer server.Close()
		suffix := createRecoverySuffix(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, req)
		require.Contains(t, suffix, "not found")
		require.Contains(t, suffix, "safe to retry")
	})

	t.Run("When the HostedCluster exists with a different infra ID, it should say not to re-run create", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeHostedClusterJSON(w, &hypershiftv1beta1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "clusters"},
				Spec:       hypershiftv1beta1.HostedClusterSpec{InfraID: "infra-other"},
			})
		}))
		defer server.Close()
		suffix := createRecoverySuffix(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, req)
		require.Contains(t, suffix, "infra-other")
		require.Contains(t, suffix, "do not re-run create")
	})

	t.Run("When the HostedCluster exists with the same infra ID, it should point at delete instead of destroy", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeHostedClusterJSON(w, &hypershiftv1beta1.HostedCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "clusters"},
				Spec:       hypershiftv1beta1.HostedClusterSpec{InfraID: "infra-abc"},
			})
		}))
		defer server.Close()
		suffix := createRecoverySuffix(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, req)
		require.Contains(t, suffix, "already exists")
		require.Contains(t, suffix, "hcp from-hub delete")
		require.NotContains(t, suffix, "destroy it")
	})
}

func TestMissingNodePoolNames(t *testing.T) {
	req := CreateRequest{NodePools: []*hypershiftv1beta1.NodePool{
		{ObjectMeta: metav1.ObjectMeta{Name: "a"}},
		nil,
		{ObjectMeta: metav1.ObjectMeta{Name: "b"}},
	}}

	t.Run("When every requested pool was created, it should return no names", func(t *testing.T) {
		created := []hypershiftv1beta1.NodePool{
			{ObjectMeta: metav1.ObjectMeta{Name: "a"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "b"}},
		}
		require.Empty(t, missingNodePoolNames(req, created))
	})

	t.Run("When a requested pool is missing, it should return its name", func(t *testing.T) {
		created := []hypershiftv1beta1.NodePool{
			{ObjectMeta: metav1.ObjectMeta{Name: "a"}},
		}
		require.Equal(t, []string{"b"}, missingNodePoolNames(req, created))
	})
}

func TestSupportedVersionList_UnmarshalJSON(t *testing.T) {
	t.Run("When the value is a list, it should decode the versions", func(t *testing.T) {
		var s supportedVersionList
		require.NoError(t, json.Unmarshal([]byte(`["4.18"]`), &s))
		require.Equal(t, supportedVersionList{"4.18"}, s)
	})

	t.Run("When the value is an object, it should decode the versions field", func(t *testing.T) {
		var s supportedVersionList
		require.NoError(t, json.Unmarshal([]byte(`{"versions":["4.19"]}`), &s))
		require.Equal(t, supportedVersionList{"4.19"}, s)
	})

	t.Run("When the value is null, it should stay empty", func(t *testing.T) {
		var s supportedVersionList
		require.NoError(t, json.Unmarshal([]byte(`null`), &s))
		require.Empty(t, s)
	})
}

func TestRunViaProxy(t *testing.T) {
	orig := createCluster
	t.Cleanup(func() { createCluster = orig })

	t.Run("When rendering succeeds, it should POST the HostedCluster to the proxy", testRunViaProxyPostsRenderedResources)
	t.Run("When hosting-cluster is omitted, it should return an error", testRunViaProxyRequiresHostingCluster)
	t.Run("When rendering fails, it should return that error", testRunViaProxyRenderError)
	t.Run("When a disallowed core flag is set, it should reject the flag", testRunViaProxyRejectsRenderFlag)
	t.Run("When a management client provider is supplied, it should pass it to createCluster", testRunViaProxyForwardsManagementClientProvider)
}

func testRunViaProxyForwardsManagementClientProvider(t *testing.T) {
	oidc := fromHubAWSOIDC{BucketName: "from-hub-bucket", Region: "eu-west-1"}
	injected := fromHubOIDCClientProvider(oidc)

	var captured *core.ClientProvider
	createCluster = func(ctx context.Context, rawOpts *core.RawCreateOptions, _ core.PlatformValidator, clientProvider *core.ClientProvider) error {
		captured = clientProvider
		return os.WriteFile(rawOpts.RenderInto, []byte(fromHubTestRenderYAML), 0o600)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()

	coreOpts := core.DefaultOptions()
	coreOpts.Name = "example"
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	require.NoError(t, runViaProxy(cmd, &Options{
		testProxyURL:   server.URL,
		HostingCluster: "local-cluster",
		Namespace:      "clusters",
	}, coreOpts, nil, injected))
	require.Same(t, injected, captured)

	mgmt, err := captured.ControllerRuntimeClientFor("")
	require.NoError(t, err)
	cm := &corev1.ConfigMap{}
	require.NoError(t, mgmt.Get(context.Background(), client.ObjectKey{
		Namespace: "kube-public",
		Name:      oidcStorageProviderS3ConfigMap,
	}, cm))
	require.Equal(t, "from-hub-bucket", cm.Data["name"])
	require.Equal(t, "eu-west-1", cm.Data["region"])
}

const fromHubTestRenderYAML = `apiVersion: v1
kind: Namespace
metadata:
  name: clusters
---
apiVersion: hypershift.openshift.io/v1beta1
kind: HostedCluster
metadata:
  name: example
  namespace: clusters
spec: {}
---
apiVersion: hypershift.openshift.io/v1beta1
kind: NodePool
metadata:
  name: example-workers
  namespace: clusters
spec:
  clusterName: example
---
apiVersion: v1
kind: Secret
metadata:
  name: pull-secret
  namespace: clusters
type: Opaque
data:
  .dockerconfigjson: e30=
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: user-ca-bundle
  namespace: clusters
`

func testRunViaProxyPostsRenderedResources(t *testing.T) {
	var method, hosting string
	var got CreateRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		method = r.Method
		hosting = r.URL.Query().Get("hostingCluster")
		body, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			http.Error(w, readErr.Error(), http.StatusBadRequest)
			return
		}
		if decErr := json.Unmarshal(body, &got); decErr != nil {
			http.Error(w, decErr.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()

	createCluster = func(ctx context.Context, rawOpts *core.RawCreateOptions, rawPlatform core.PlatformValidator, clientProvider *core.ClientProvider) error {
		require.NotEmpty(t, rawOpts.RenderInto)
		return os.WriteFile(rawOpts.RenderInto, []byte(fromHubTestRenderYAML), 0o600)
	}

	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.SetOut(&out)
	err := runViaProxy(cmd, &Options{
		testProxyURL:   server.URL,
		HostingCluster: "local-cluster",
		Namespace:      "clusters",
	}, core.DefaultOptions(), nil, nil)
	require.NoError(t, err)
	require.Equal(t, http.MethodPost, method)
	require.Equal(t, "local-cluster", hosting)
	require.Contains(t, out.String(), "example")
	require.Equal(t, "example", got.HostedCluster.Name)
	require.Len(t, got.NodePools, 1)
	require.Equal(t, "example-workers", got.NodePools[0].Name)
	require.Len(t, got.Secrets, 1)
	require.Len(t, got.ExtraObjects, 1)
	require.Equal(t, LabelFromHubCLIValue, got.HostedCluster.Labels[LabelFromHubCLI])
}

func testRunViaProxyRequiresHostingCluster(t *testing.T) {
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	err := runViaProxy(cmd, &Options{Namespace: "clusters"}, core.DefaultOptions(), nil, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "--hosting-cluster")
}

func testRunViaProxyRenderError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	createCluster = func(ctx context.Context, rawOpts *core.RawCreateOptions, rawPlatform core.PlatformValidator, clientProvider *core.ClientProvider) error {
		return os.ErrPermission
	}
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	err := runViaProxy(cmd, &Options{
		testProxyURL:   server.URL,
		HostingCluster: "local-cluster",
		Namespace:      "clusters",
	}, core.DefaultOptions(), nil, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "render resources")
}

func testRunViaProxyRejectsRenderFlag(t *testing.T) {
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	coreOpts := core.DefaultOptions()
	bindCoreCreateFlags(coreOpts, cmd.Flags())
	require.NoError(t, cmd.ParseFlags([]string{"--render"}))
	err := runViaProxy(cmd, &Options{
		HostingCluster: "local-cluster",
		Namespace:      "clusters",
	}, coreOpts, nil, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "--render")
}
