package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	e2eutil "github.com/openshift/hypershift/test/e2e/util"
	"github.com/openshift/hypershift/test/e2e/v2/util/mirrorregistry"

	imagev1 "github.com/openshift/api/image/v1"

	"k8s.io/apimachinery/pkg/api/resource"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"github.com/spf13/cobra"
)

// MirrorRegistryOptions configures the mirror-registry command: it deploys the
// e2e v2 mirror registry fixture on the management cluster, signed by a CA the
// CI job generated earlier (and that the management cluster already trusts),
// mirrors full release payloads into it, and writes the resulting
// --registry-overrides mapping for the later CI steps. It runs in its own
// namespace, separate from the mirror the AWS image-mirroring variant deploys in
// PreCreate.
type MirrorRegistryOptions struct {
	Namespace               string
	CACertFile              string
	CAKeyFile               string
	PullSecretFile          string
	ReleaseImages           []string
	ReleaseMirrorRepository string
	StorageSize             string
	OverridesFile           string
	EnvFile                 string
	Timeout                 time.Duration
}

func mirrorRegistryCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "mirror-registry",
		Short: "Deploys and populates the e2e mirror registry on a management cluster and writes the registry overrides for the CI job",
	}

	opts := &MirrorRegistryOptions{
		Namespace:   "test-mirror-registry-ho",
		StorageSize: "40Gi",
		Timeout:     90 * time.Minute,
	}

	cmd.Flags().StringVar(&opts.Namespace, "namespace", opts.Namespace, "Namespace of the mirror registry")
	cmd.Flags().StringVar(&opts.CACertFile, "ca-cert-file", opts.CACertFile, "PEM CA certificate that signs the mirror serving certificate")
	cmd.Flags().StringVar(&opts.CAKeyFile, "ca-key-file", opts.CAKeyFile, "PEM private key of --ca-cert-file")
	cmd.Flags().StringVar(&opts.PullSecretFile, "pull-secret-file", opts.PullSecretFile, ".dockerconfigjson to read the release payloads from their source")
	cmd.Flags().StringArrayVar(&opts.ReleaseImages, "release-image", opts.ReleaseImages, "Release payload to mirror, by digest (repeatable)")
	cmd.Flags().StringVar(&opts.ReleaseMirrorRepository, "release-mirror-repository", opts.ReleaseMirrorRepository, "Repository path on the mirror that receives every payload; required with more than one --release-image")
	cmd.Flags().StringVar(&opts.StorageSize, "storage-size", opts.StorageSize, "Size of the mirror registry volume (about 22Gi per payload)")
	cmd.Flags().StringVar(&opts.OverridesFile, "overrides-file", opts.OverridesFile, "Output: one source=mirror pair per line")
	cmd.Flags().StringVar(&opts.EnvFile, "env-file", opts.EnvFile, "Output: shell file exporting E2E_REGISTRY_OVERRIDES")
	cmd.Flags().DurationVar(&opts.Timeout, "timeout", opts.Timeout, "Deadline for the deployment and the payload copy")

	cmd.Run = func(cmd *cobra.Command, args []string) {
		ctrl.SetLogger(zap.New(zap.UseDevMode(true)))
		ctx, cancel := context.WithTimeout(ctrl.SetupSignalHandler(), opts.Timeout)
		defer cancel()

		cl, err := e2eutil.GetClient()
		if err != nil {
			log.Error(err, "failed to get k8s client")
			os.Exit(1)
		}
		if err := opts.Run(ctx, cl); err != nil {
			log.Error(err, "failed to set up the mirror registry")
			os.Exit(1)
		}
	}

	return cmd
}

// Validate checks the options before anything is deployed.
func (o *MirrorRegistryOptions) Validate() error {
	var problems []string
	if o.CACertFile == "" || o.CAKeyFile == "" {
		problems = append(problems, "--ca-cert-file and --ca-key-file are required")
	}
	if o.PullSecretFile == "" {
		problems = append(problems, "--pull-secret-file is required")
	}
	if len(o.ReleaseImages) == 0 {
		problems = append(problems, "--release-image is required")
	}
	if o.Namespace == "" {
		problems = append(problems, "--namespace is required")
	}
	if o.Timeout <= 0 {
		problems = append(problems, "--timeout must be positive")
	}
	if len(o.ReleaseImages) > 1 && o.ReleaseMirrorRepository == "" {
		problems = append(problems, "--release-mirror-repository is required with more than one --release-image: the payloads share component repositories, and an override maps each source to one mirror")
	}
	if o.OverridesFile == "" || o.EnvFile == "" {
		problems = append(problems, "--overrides-file and --env-file are required")
	} else if mirrorRegistrySamePath(o.OverridesFile, o.EnvFile) {
		problems = append(problems, "--overrides-file and --env-file must be different files")
	}
	if _, err := resource.ParseQuantity(o.StorageSize); err != nil {
		problems = append(problems, fmt.Sprintf("--storage-size: %v", err))
	}
	if len(problems) > 0 {
		return fmt.Errorf("invalid options: %s", strings.Join(problems, "; "))
	}
	return nil
}

// mirrorRegistrySamePath reports whether two paths name the same file,
// comparing their absolute, cleaned forms (relative paths resolve against the
// working directory).
func mirrorRegistrySamePath(a, b string) bool {
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return absA == absB
}

// Run deploys and populates the mirror and writes the output files.
func (o *MirrorRegistryOptions) Run(ctx context.Context, cl client.Client) error {
	if err := o.Validate(); err != nil {
		return err
	}
	certPEM, err := os.ReadFile(o.CACertFile)
	if err != nil {
		return fmt.Errorf("read CA certificate: %w", err)
	}
	keyPEM, err := os.ReadFile(o.CAKeyFile)
	if err != nil {
		return fmt.Errorf("read CA key: %w", err)
	}
	pullSecret, err := os.ReadFile(o.PullSecretFile)
	if err != nil {
		return fmt.Errorf("read pull secret: %w", err)
	}
	copierImage, err := mirrorRegistryCLIImage(ctx, cl)
	if err != nil {
		return err
	}

	registry, err := mirrorregistry.New(cl, mirrorregistry.Options{
		Namespace:   o.Namespace,
		CA:          &mirrorregistry.KeyPair{CertPEM: certPEM, KeyPEM: keyPEM},
		CopierImage: copierImage,
		Storage:     mirrorregistry.StorageOptions{Size: resource.MustParse(o.StorageSize)},
	})
	if err != nil {
		return fmt.Errorf("configure mirror registry: %w", err)
	}
	log.Info("Mirroring release payloads", "namespace", o.Namespace, "releases", o.ReleaseImages, "repository", o.ReleaseMirrorRepository)
	result, err := registry.Setup(ctx, mirrorregistry.MirrorRequest{
		ReleaseImages:           o.ReleaseImages,
		ReleaseMirrorRepository: o.ReleaseMirrorRepository,
		SourcePullSecret:        pullSecret,
	})
	if err != nil {
		return fmt.Errorf("mirror release payloads: %w", err)
	}
	overrides, err := mirrorRegistryOverrides(result)
	if err != nil {
		return err
	}
	if err := os.WriteFile(o.OverridesFile, []byte(mirrorRegistryOverridesFile(overrides)), 0644); err != nil {
		return fmt.Errorf("write overrides file: %w", err)
	}
	if err := os.WriteFile(o.EnvFile, []byte(mirrorRegistryEnvFile(overrides)), 0644); err != nil {
		return fmt.Errorf("write env file: %w", err)
	}
	log.Info("Mirror registry ready", "host", result.Host, "overrides", mirrorRegistryFormatOverrides(overrides))
	return nil
}

// mirrorRegistryCLIImage returns the "oc" image for the fixture copy Job: the
// imported latest tag of the openshift/cli ImageStream, by digest.
func mirrorRegistryCLIImage(ctx context.Context, cl client.Client) (string, error) {
	stream := &imagev1.ImageStream{}
	if err := cl.Get(ctx, client.ObjectKey{Namespace: "openshift", Name: "cli"}, stream); err != nil {
		return "", fmt.Errorf("read ImageStream openshift/cli: %w", err)
	}
	for _, tag := range stream.Status.Tags {
		if tag.Tag == "latest" && len(tag.Items) > 0 && strings.Contains(tag.Items[0].DockerImageReference, "@sha256:") {
			return tag.Items[0].DockerImageReference, nil
		}
	}
	return "", fmt.Errorf("ImageStream openshift/cli has no imported latest tag by digest")
}

// mirrorRegistryOverrides builds the --registry-overrides mapping from the
// fixture result: every mirrored source repository maps to its only mirror
// repository, which must be on the mirror host.
func mirrorRegistryOverrides(result *mirrorregistry.Result) (map[string]string, error) {
	if result == nil || result.Host == "" {
		return nil, fmt.Errorf("mirror result has no host")
	}
	if len(result.ImageContentSources) == 0 {
		return nil, fmt.Errorf("mirror result has no image content sources")
	}
	overrides := map[string]string{}
	for _, ics := range result.ImageContentSources {
		if ics.Source == "" {
			return nil, fmt.Errorf("mirror result has an empty source")
		}
		if len(ics.Mirrors) != 1 {
			return nil, fmt.Errorf("mirror source %q has %d mirrors, want exactly 1", ics.Source, len(ics.Mirrors))
		}
		mirror := ics.Mirrors[0]
		if !strings.HasPrefix(mirror, result.Host+"/") {
			return nil, fmt.Errorf("mirror %q of source %q is not a repository on %s", mirror, ics.Source, result.Host)
		}
		if _, dup := overrides[ics.Source]; dup {
			return nil, fmt.Errorf("duplicate mirror source %q", ics.Source)
		}
		overrides[ics.Source] = mirror
	}
	return overrides, nil
}

// mirrorRegistrySortedPairs returns the overrides as sorted source=mirror
// pairs.
func mirrorRegistrySortedPairs(overrides map[string]string) []string {
	pairs := make([]string, 0, len(overrides))
	for source, mirror := range overrides {
		pairs = append(pairs, source+"="+mirror)
	}
	sort.Strings(pairs)
	return pairs
}

// mirrorRegistryFormatOverrides formats overrides as a --registry-overrides
// value.
func mirrorRegistryFormatOverrides(overrides map[string]string) string {
	return strings.Join(mirrorRegistrySortedPairs(overrides), ",")
}

// mirrorRegistryOverridesFile formats overrides as one source=mirror pair per
// line, the format the openshift/release steps read
// (SHARED_DIR/hypershift_operator_registry_overrides).
func mirrorRegistryOverridesFile(overrides map[string]string) string {
	return strings.Join(mirrorRegistrySortedPairs(overrides), "\n") + "\n"
}

// mirrorRegistryEnvFile formats a shell file that exports
// E2E_REGISTRY_OVERRIDES for the e2e v2 tests. The value has no shell
// metacharacters (registry hosts and repository paths), single quotes guard it
// anyway.
func mirrorRegistryEnvFile(overrides map[string]string) string {
	return fmt.Sprintf("export E2E_REGISTRY_OVERRIDES='%s'\n", mirrorRegistryFormatOverrides(overrides))
}
