//go:build hcpsim

package hcp

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/openshift/hypershift/test/integration/internal/hcpsim"
)

type demoSession struct {
	terminal   *os.File
	input      *bufio.Reader
	kubeconfig map[string]string
	step       *int
}

type simulatorView struct {
	plane string
	args  []string
}

func managementView(args ...string) simulatorView {
	return simulatorView{plane: "management", args: args}
}
func guestView(args ...string) simulatorView { return simulatorView{plane: "guest", args: args} }

func (run *simulatorRun) startDemo(ctx context.Context, env *hcpsim.Environment) *demoSession {
	GinkgoHelper()
	if !run.demo {
		return nil
	}
	terminal, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	Expect(err).NotTo(HaveOccurred(), "HCP_SIM_DEMO=1 requires an interactive terminal")
	DeferCleanup(func() { _ = terminal.Close() })
	_, err = exec.LookPath("kubectl")
	Expect(err).NotTo(HaveOccurred(), "HCP_SIM_DEMO=1 requires kubectl on PATH")
	demo := &demoSession{
		terminal: terminal, input: bufio.NewReader(terminal),
		kubeconfig: map[string]string{"management": env.ManagementKubeconfigPath, "guest": env.GuestKubeconfigPath},
		step:       &run.demoStep,
	}
	scenario := CurrentSpecReport().FullText()
	if _, name, found := strings.Cut(scenario, "] "); found && strings.HasPrefix(scenario, "[") {
		scenario = name
	}
	_, err = fmt.Fprintf(terminal, "\n=== Scenario: %s ===\nThis spec has its own APIs and kubeconfigs. Use the commands printed for this scenario.\n", scenario)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() {
		_, _ = fmt.Fprintf(terminal, "\n=== Leaving scenario: %s ===\nIts APIs and kubeconfigs are being torn down.\n", scenario)
	})
	views := []simulatorView{managementView("get", "--raw=/readyz")}
	if env.Guest != nil {
		views = append(views, guestView("get", "--raw=/readyz"))
	}
	demo.checkpoint(ctx, "Scenario APIs are ready", fmt.Sprintf(
		"%s\nenvtest started a local kube-apiserver and etcd pair per API. Inspect the test process's children:\n  pgrep -fl -P %d 'kube-apiserver|etcd'",
		env.APIServerSummary(), os.Getpid()), views...)
	return demo
}

func (d *demoSession) checkpoint(ctx context.Context, title, detail string, views ...simulatorView) {
	if d == nil {
		return
	}
	GinkgoHelper()
	Expect(d.pause(ctx, title, detail, views...)).To(Succeed())
}

func (d *demoSession) pause(ctx context.Context, title, detail string, views ...simulatorView) error {
	(*d.step)++
	if _, err := fmt.Fprintf(d.terminal, "\n=== Demo %02d | %s ===\n%s\n", *d.step, title, detail); err != nil {
		return err
	}
	for _, view := range views {
		inspectCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		config := d.kubeconfig[view.plane]
		args := append([]string{"--kubeconfig", config, "--request-timeout=4s"}, view.args...)
		output, err := exec.CommandContext(inspectCtx, "kubectl", args...).CombinedOutput()
		cancel()
		// Print a shell-safe command that does not use the user's current context.
		quotedConfig := "'" + strings.ReplaceAll(config, "'", "'\"'\"'") + "'"
		fmt.Fprintf(d.terminal, "\n[%s] kubectl --kubeconfig %s %s\n%s", view.plane, quotedConfig, strings.Join(view.args, " "), output)
		if len(output) == 0 && err == nil {
			fmt.Fprintln(d.terminal, "(no matching objects)")
		} else if len(output) == 0 || output[len(output)-1] != '\n' {
			fmt.Fprintln(d.terminal)
		}
		if err != nil {
			fmt.Fprintf(d.terminal, "Inspection exited with: %v\n", err)
		}
	}
	if _, err := fmt.Fprint(d.terminal, "\nInspect in another terminal, then press Enter to continue.\n"); err != nil {
		return err
	}
	entered := make(chan error, 1)
	go func() {
		_, err := d.input.ReadString('\n')
		entered <- err
	}()
	select {
	case err := <-entered:
		return err
	case <-ctx.Done():
		// Cancel the outstanding read before allowing teardown to proceed.
		_ = d.terminal.Close()
		return ctx.Err()
	}
}
