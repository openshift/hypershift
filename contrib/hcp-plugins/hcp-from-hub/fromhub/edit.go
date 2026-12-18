package fromhub

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	hypershiftv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/yaml"

	"github.com/spf13/cobra"
)

// openInEditorFn opens the edit buffer in $EDITOR. Tests replace it to avoid running a shell.
var openInEditorFn = openInEditor

var editorExtraArgPattern = regexp.MustCompile(`^(-[a-zA-Z]|--[a-zA-Z0-9-]+)$`)

func newEditCommand(opts *Options) *cobra.Command {
	versionCheck := false
	cmd := &cobra.Command{
		Use:   "edit <name>",
		Short: "Edit a HostedCluster and its NodePools in your $EDITOR (like kubectl edit)",
		Long: `Opens the live ResourceBundle in $EDITOR and PUTs only changed objects back
through the HCP proxy. Use --version-check to compare the CLI build to the
hosting HyperShift operator before editing so typed YAML decoding stays aligned with
the operator API.`,
		SilenceUsage: true,
		Args:         cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runEdit(cmd, opts, args[0], versionCheck)
		},
	}
	cmd.Flags().BoolVar(&versionCheck, "version-check", false,
		"Compare the CLI build to the hosting HyperShift operator version metadata before editing")
	return cmd
}

func runEdit(cmd *cobra.Command, opts *Options, name string, versionCheck bool) error {
	if err := requireHostingCluster(opts); err != nil {
		return err
	}
	if versionCheck {
		if err := ensureCLIVersionMatchesHosting(cmd.Context(), opts); err != nil {
			return err
		}
	}

	bundle, err := getResourceBundleFromProxy(cmd.Context(), opts, name)
	if err != nil {
		return fmt.Errorf("GET HostedCluster: %w", err)
	}
	if bundle == nil || bundle.HostedCluster == nil {
		return fmt.Errorf("HostedCluster %q was not found on hosting cluster %q", name, opts.HostingCluster)
	}

	editYAML, err := marshalBundleForEdit(bundle, opts.HostingCluster)
	if err != nil {
		return fmt.Errorf("marshal to YAML: %w", err)
	}

	content := editYAML
	var serverErrMsg string
	var lastRejectedPut error
	serverErrAttempts := 0
	const maxEditServerErrAttempts = 8

	for {
		editContent := content
		if serverErrMsg != "" {
			editContent = []byte(commentErrorLines(serverErrMsg) + string(content))
			serverErrMsg = ""
		}

		edited, changed, err := openInEditorFn(cmd.Context(), editContent)
		if err != nil {
			return err
		}
		if !changed {
			if lastRejectedPut != nil {
				msg := fmt.Errorf("edit closed after the proxy rejected the last save: %w", lastRejectedPut)
				path, saveErr := saveEditDraft(content)
				if saveErr != nil {
					return fmt.Errorf("%w (failed to save a draft of your changes: %w)", msg, saveErr)
				}
				return fmt.Errorf("%w; unsaved draft written to %s", msg, path)
			}
			fmt.Fprintln(cmd.OutOrStdout(), "Edit canceled, no changes made.")
			return nil
		}
		lastRejectedPut = nil

		updated, changeSummary, err := bundleForPut(bundle, edited, opts.Namespace)
		if err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(),
				"error: the edited file failed validation: %v\n"+
					"A copy of your changes is in the editor; fix the error and save again.\n", err)
			content = edited
			continue
		}
		if changeSummary.Empty() {
			fmt.Fprintln(cmd.OutOrStdout(), "No effective changes after parsing.")
			return nil
		}

		if err := finalizePutBundle(bundle, updated, changeSummary); err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(),
				"error: failed to prepare the update for the proxy: %v\n"+
					"A copy of your changes is in the editor; fix the error and save again.\n", err)
			content = edited
			continue
		}

		if err := putResourceBundle(cmd.Context(), opts, name, updated); err != nil {
			var conflict *conflictError
			if errors.As(err, &conflict) {
				return conflictWithDraft(name, edited, err)
			}
			var proxyErr *proxyHTTPError
			if errors.As(err, &proxyErr) {
				code := proxyErr.StatusCode()
				if code >= http.StatusInternalServerError || code == http.StatusForbidden {
					// A 5xx can be a spoke PUT failure the CLI cannot fix by
					// editing (including conflicts surfaced as 502), so the
					// command exits; the edited YAML is preserved as a draft
					// exactly like the 409 path so the user does not lose
					// their changes.
					return conflictWithDraft(name, edited, fmt.Errorf(
						"proxy rejected the update (HTTP %d): %s; re-run `hcp from-hub edit %s` to fetch the latest resource versions before retrying",
						code, strings.TrimSpace(proxyErr.detail), name,
					))
				}
				refreshed, getErr := getResourceBundleFromProxy(cmd.Context(), opts, name)
				if getErr != nil {
					return fmt.Errorf("after PUT HTTP %d, refresh from proxy failed: %w", code, getErr)
				}
				if refreshed == nil || refreshed.HostedCluster == nil {
					return fmt.Errorf("after PUT HTTP %d, HostedCluster %q was not found on hosting cluster %q", code, name, opts.HostingCluster)
				}
				bundle = refreshed
				serverErrAttempts++
				if serverErrAttempts >= maxEditServerErrAttempts {
					return fmt.Errorf("proxy rejected the update after %d attempts: %w", serverErrAttempts, err)
				}
				lastRejectedPut = err
				serverErrMsg = err.Error() + " (refetched latest objects from the proxy; fix and save again)"
				content = edited
				continue
			}
			return fmt.Errorf("PUT failed: %w", err)
		}

		for _, line := range changeSummary.Lines() {
			fmt.Fprintln(cmd.OutOrStdout(), line)
		}
		return nil
	}
}

type editChangeSummary struct {
	hostedCluster bool
	nodePools     []string
}

func (s editChangeSummary) Empty() bool {
	return !s.hostedCluster && len(s.nodePools) == 0
}

func (s editChangeSummary) Lines() []string {
	var lines []string
	if s.hostedCluster {
		lines = append(lines, "hostedcluster edited")
	}
	for _, np := range s.nodePools {
		lines = append(lines, fmt.Sprintf("nodepool/%s edited", np))
	}
	return lines
}

// marshalBundleForEdit renders the HostedCluster and NodePools as multi-document YAML.
func marshalBundleForEdit(bundle *ResourceBundle, hostingCluster string) ([]byte, error) {
	if bundle == nil || bundle.HostedCluster == nil {
		return nil, fmt.Errorf("bundle is missing hostedCluster")
	}
	hc := bundle.HostedCluster
	hcYAML, err := yaml.Marshal(hc)
	if err != nil {
		return nil, fmt.Errorf("marshal HostedCluster: %w", err)
	}
	nodePools := slices.Clone(bundle.NodePools)
	slices.SortFunc(nodePools, func(a, b hypershiftv1beta1.NodePool) int {
		return strings.Compare(a.Name, b.Name)
	})
	header := fmt.Sprintf(
		"# Edit HostedCluster and NodePool objects below.\n"+
			"# Saving without changes exits without updating.\n"+
			"# Documents are separated by '---'. Namespace objects are omitted.\n"+
			"# HostedCluster name and namespace cannot be changed.\n"+
			"# HostedCluster %s/%s on hosting cluster %q\n\n",
		hc.Namespace, hc.Name, hostingCluster,
	)
	var buf bytes.Buffer
	buf.WriteString(header)
	buf.Write(hcYAML)
	for i := range nodePools {
		npYAML, err := yaml.Marshal(&nodePools[i])
		if err != nil {
			return nil, fmt.Errorf("marshal NodePool %q: %w", nodePools[i].Name, err)
		}
		buf.WriteString("\n---\n")
		buf.Write(npYAML)
	}
	return buf.Bytes(), nil
}

// bundleForPut parses multi-document edited YAML into a PUT bundle, preserving
// metadata.resourceVersion values from the fetched bundle.
func bundleForPut(original *ResourceBundle, edited []byte, expectedNamespace string) (*ResourceBundle, editChangeSummary, error) {
	if original == nil || original.HostedCluster == nil {
		return nil, editChangeSummary{}, fmt.Errorf("fetched ResourceBundle is missing hostedCluster")
	}
	docs, err := splitYAMLDocsForEdit(edited)
	if err != nil {
		return nil, editChangeSummary{}, err
	}
	if len(docs) == 0 {
		return nil, editChangeSummary{}, fmt.Errorf("edited file did not include any documents")
	}

	var (
		updatedHC *hypershiftv1beta1.HostedCluster
		updatedNP []hypershiftv1beta1.NodePool
	)
	type originalNodePoolMeta struct {
		resourceVersion string
		namespace       string
	}
	originalNP := make(map[string]originalNodePoolMeta, len(original.NodePools))
	for i := range original.NodePools {
		np := &original.NodePools[i]
		if np.Name != "" {
			originalNP[np.Name] = originalNodePoolMeta{resourceVersion: np.ResourceVersion, namespace: np.Namespace}
		}
	}
	seenNP := make(map[string]struct{}, len(original.NodePools))

	for _, doc := range docs {
		var typeMeta metav1.TypeMeta
		if err := yaml.Unmarshal(doc, &typeMeta); err != nil {
			return nil, editChangeSummary{}, fmt.Errorf("parse document type: %w", err)
		}
		switch typeMeta.Kind {
		case "HostedCluster":
			if updatedHC != nil {
				return nil, editChangeSummary{}, fmt.Errorf("edited file includes more than one HostedCluster document")
			}
			var hc hypershiftv1beta1.HostedCluster
			if err := yaml.UnmarshalStrict(doc, &hc); err != nil {
				return nil, editChangeSummary{}, err
			}
			if hc.Name == "" {
				return nil, editChangeSummary{}, fmt.Errorf("edited HostedCluster did not include metadata.name")
			}
			if hc.Name != original.HostedCluster.Name {
				return nil, editChangeSummary{}, fmt.Errorf("HostedCluster name %q cannot be changed (expected %q)", hc.Name, original.HostedCluster.Name)
			}
			ns, err := requireEditNamespace("HostedCluster", hc.Name, hc.Namespace, original.HostedCluster.Namespace, expectedNamespace)
			if err != nil {
				return nil, editChangeSummary{}, err
			}
			hc.Namespace = ns
			hc.ResourceVersion = original.HostedCluster.ResourceVersion
			updatedHC = &hc
		case "NodePool":
			var np hypershiftv1beta1.NodePool
			if err := yaml.UnmarshalStrict(doc, &np); err != nil {
				return nil, editChangeSummary{}, err
			}
			if np.Name == "" {
				return nil, editChangeSummary{}, fmt.Errorf("edited NodePool did not include metadata.name")
			}
			if _, dup := seenNP[np.Name]; dup {
				return nil, editChangeSummary{}, fmt.Errorf("edited file includes more than one NodePool document for %q", np.Name)
			}
			seenNP[np.Name] = struct{}{}
			meta, ok := originalNP[np.Name]
			if !ok {
				return nil, editChangeSummary{}, fmt.Errorf("cannot add NodePool %q via from-hub edit (not present on the hosting cluster)", np.Name)
			}
			ns, err := requireEditNamespace("NodePool", np.Name, np.Namespace, meta.namespace, expectedNamespace)
			if err != nil {
				return nil, editChangeSummary{}, err
			}
			np.Namespace = ns
			np.ResourceVersion = meta.resourceVersion
			updatedNP = append(updatedNP, np)
		default:
			if typeMeta.Kind == "" {
				return nil, editChangeSummary{}, fmt.Errorf("edited document is missing kind")
			}
			return nil, editChangeSummary{}, fmt.Errorf("unsupported kind %q in from-hub edit (only HostedCluster and NodePool)", typeMeta.Kind)
		}
	}
	if updatedHC == nil {
		return nil, editChangeSummary{}, fmt.Errorf("edited file must include a HostedCluster document")
	}

	updated := &ResourceBundle{
		Namespace:     original.Namespace,
		HostedCluster: updatedHC,
		NodePools:     updatedNP,
		ExtraObjects:  original.ExtraObjects,
	}
	summary, err := summarizeBundleChanges(original, updated)
	if err != nil {
		return nil, editChangeSummary{}, err
	}
	return updated, summary, nil
}

// requireEditNamespace keeps an empty edited namespace as the GET value and
// rejects a change away from the GET namespace or --namespace.
func requireEditNamespace(kind, name, edited, original, flagNamespace string) (string, error) {
	ns := edited
	if ns == "" {
		ns = original
	}
	if ns == "" {
		ns = flagNamespace
	}
	if original != "" && ns != original {
		return "", fmt.Errorf("%s %q namespace %q cannot be changed (expected %q)", kind, name, ns, original)
	}
	if flagNamespace != "" && ns != flagNamespace {
		return "", fmt.Errorf("%s %q namespace %q does not match --namespace %q", kind, name, ns, flagNamespace)
	}
	return ns, nil
}

func summarizeBundleChanges(original, updated *ResourceBundle) (editChangeSummary, error) {
	var summary editChangeSummary

	origHC, err := roundTripHostedCluster(original.HostedCluster)
	if err != nil {
		return summary, err
	}
	origHC.ResourceVersion = original.HostedCluster.ResourceVersion
	updHC, err := roundTripHostedCluster(updated.HostedCluster)
	if err != nil {
		return summary, err
	}
	updHC.ResourceVersion = original.HostedCluster.ResourceVersion
	if !equality.Semantic.DeepEqual(origHC, updHC) {
		summary.hostedCluster = true
	}

	origByName := make(map[string]*hypershiftv1beta1.NodePool, len(original.NodePools))
	for i := range original.NodePools {
		np := original.NodePools[i]
		origByName[np.Name] = &np
	}
	for i := range updated.NodePools {
		np := updated.NodePools[i]
		orig, ok := origByName[np.Name]
		if !ok {
			continue
		}
		origRT, err := roundTripNodePool(orig)
		if err != nil {
			return summary, err
		}
		origRT.ResourceVersion = orig.ResourceVersion
		updRT, err := roundTripNodePool(&np)
		if err != nil {
			return summary, err
		}
		updRT.ResourceVersion = orig.ResourceVersion
		if !equality.Semantic.DeepEqual(origRT, updRT) {
			summary.nodePools = append(summary.nodePools, np.Name)
		}
	}
	slices.Sort(summary.nodePools)
	return summary, nil
}

func roundTripNodePool(np *hypershiftv1beta1.NodePool) (*hypershiftv1beta1.NodePool, error) {
	encoded, err := yaml.Marshal(np)
	if err != nil {
		return nil, fmt.Errorf("marshal NodePool: %w", err)
	}
	var decoded hypershiftv1beta1.NodePool
	if err := yaml.Unmarshal(encoded, &decoded); err != nil {
		return nil, fmt.Errorf("unmarshal NodePool: %w", err)
	}
	return &decoded, nil
}

func roundTripHostedCluster(hc *hypershiftv1beta1.HostedCluster) (*hypershiftv1beta1.HostedCluster, error) {
	encoded, err := yaml.Marshal(hc)
	if err != nil {
		return nil, fmt.Errorf("marshal HostedCluster: %w", err)
	}
	var decoded hypershiftv1beta1.HostedCluster
	if err := yaml.Unmarshal(encoded, &decoded); err != nil {
		return nil, fmt.Errorf("unmarshal HostedCluster: %w", err)
	}
	return &decoded, nil
}

// openInEditor writes content to a temp file, opens it in the user's preferred
// editor ($VISUAL → $EDITOR → platform default), and returns the (possibly
// modified) file content plus whether it changed.
func openInEditor(ctx context.Context, content []byte) (edited []byte, changed bool, err error) {
	tmp, err := os.CreateTemp("", "hcp-edit-*.yaml")
	if err != nil {
		return nil, false, fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() {
		if rmErr := os.Remove(tmpPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "warning: could not remove editor temp file %q: %v\n", tmpPath, rmErr)
		}
	}()

	if _, err := tmp.Write(content); err != nil {
		closeErr := tmp.Close()
		return nil, false, fmt.Errorf("write temp file: %w", errors.Join(err, closeErr))
	}
	if err := tmp.Close(); err != nil {
		return nil, false, fmt.Errorf("close temp file: %w", err)
	}

	editor := resolveEditor()
	parts, err := splitEditorArgs(editor)
	if err != nil {
		return nil, false, err
	}
	programName := filepath.Base(parts[0])
	execPath, err := lookupAllowedEditor(programName)
	if err != nil {
		return nil, false, err
	}
	if err := validateEditorExtraArgs(parts[1:]); err != nil {
		return nil, false, err
	}
	draftPath := tmpPath
	editorArgs := append(slices.Clone(parts[1:]), draftPath)

	editorCmd := exec.CommandContext(ctx, execPath, editorArgs...)
	editorCmd.Path = execPath
	editorCmd.Stdin = os.Stdin
	editorCmd.Stdout = os.Stdout
	editorCmd.Stderr = os.Stderr
	if err := editorCmd.Run(); err != nil {
		return nil, false, fmt.Errorf("editor %q exited with error: %w", editor, err)
	}

	edited, err = os.ReadFile(tmpPath)
	if err != nil {
		return nil, false, fmt.Errorf("read edited file: %w", err)
	}

	return edited, !bytes.Equal(content, edited), nil
}

func commentErrorLines(msg string) string {
	var b strings.Builder
	b.WriteString("# ERROR applying last save:\n")
	for _, line := range strings.Split(msg, "\n") {
		b.WriteString("# ")
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

// lookupAllowedEditor resolves a supported editor name via PATH. The executable
// passed to exec.CommandContext never comes from user-controlled path strings.
func lookupAllowedEditor(name string) (string, error) {
	var lookup string
	switch strings.TrimSpace(name) {
	case "vi":
		lookup = "vi"
	case "vim":
		lookup = "vim"
	case "nvim":
		lookup = "nvim"
	case "nano":
		lookup = "nano"
	case "emacs":
		lookup = "emacs"
	case "code":
		lookup = "code"
	case "code-insiders":
		lookup = "code-insiders"
	case "notepad":
		lookup = "notepad"
	case "ed":
		lookup = "ed"
	case "true":
		lookup = "true"
	case "false":
		lookup = "false"
	default:
		return "", fmt.Errorf("editor %q is not allowed for from-hub edit; use a standard editor on PATH (vi, vim, nano, emacs, code)", name)
	}
	resolved, err := exec.LookPath(lookup)
	if err != nil {
		return "", fmt.Errorf("editor %q not found on PATH: %w", name, err)
	}
	return resolved, nil
}

func validateEditorExtraArgs(args []string) error {
	for _, arg := range args {
		if strings.ContainsAny(arg, "\x00\r\n") {
			return fmt.Errorf("editor argument %q contains invalid characters", arg)
		}
		if !editorExtraArgPattern.MatchString(arg) {
			return fmt.Errorf("editor argument %q is not an allowed flag", arg)
		}
	}
	return nil
}

func splitEditorArgs(editor string) ([]string, error) {
	editor = strings.TrimSpace(editor)
	if editor == "" {
		return nil, fmt.Errorf("editor is empty")
	}
	if strings.ContainsAny(editor, `"'`) {
		r := csv.NewReader(strings.NewReader(editor))
		r.Comma = ' '
		r.LazyQuotes = true
		r.FieldsPerRecord = -1
		parts, err := r.Read()
		if err != nil {
			return nil, fmt.Errorf("parse editor %q: %w", editor, err)
		}
		if len(parts) == 0 || parts[0] == "" {
			return nil, fmt.Errorf("editor is empty")
		}
		return parts, nil
	}
	parts := strings.Fields(editor)
	if len(parts) == 0 || parts[0] == "" {
		return nil, fmt.Errorf("editor is empty")
	}
	return parts, nil
}

func conflictWithDraft(name string, draft []byte, err error) error {
	path, saveErr := saveEditDraft(draft)
	msg := editUpdateError(name, err)
	if saveErr != nil {
		return fmt.Errorf("%w (failed to save draft: %w)", msg, saveErr)
	}
	return fmt.Errorf("%w; unsaved draft written to %s", msg, path)
}

func saveEditDraft(content []byte) (string, error) {
	tmp, err := os.CreateTemp("", "hcp-edit-draft-*.yaml")
	if err != nil {
		return "", err
	}
	path := tmp.Name()
	if _, err := tmp.Write(content); err != nil {
		closeErr := tmp.Close()
		removeErr := os.Remove(path)
		return "", fmt.Errorf("write draft: %w", errors.Join(err, closeErr, removeErr))
	}
	if err := tmp.Close(); err != nil {
		removeErr := os.Remove(path)
		return "", fmt.Errorf("close draft %s: %w", path, errors.Join(err, removeErr))
	}
	return path, nil
}

// resolveEditor returns the editor to use: $VISUAL → $EDITOR → platform default.
func resolveEditor() string {
	if v := strings.TrimSpace(os.Getenv("VISUAL")); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("EDITOR")); v != "" {
		return v
	}
	if runtime.GOOS == "windows" {
		return "notepad"
	}
	return "vi"
}
