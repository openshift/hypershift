//go:build hcpsim

package hcp

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/openshift/hypershift/test/integration/internal/hcpsim"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

type simulatorRun struct {
	config   hcpsim.Config
	demo     bool
	demoStep int
}

// The suite owns config and demo numbering. Each spec owns its own environment.
var activeRun *simulatorRun

func TestHCPSimulator(t *testing.T) {
	cfg := hcpsim.Config{
		HyperShiftCRDs: "../../../cmd/install/assets/crds",
		OpenShiftAPI:   os.Getenv("HCP_SIM_OPENSHIFT_API_DIR"),
		CAPIBinary:     os.Getenv("HCP_SIM_CAPI_BIN"),
		CAPICRDs:       os.Getenv("HCP_SIM_CAPI_CRD_DIR"),
	}
	run := &simulatorRun{config: cfg, demo: os.Getenv("HCP_SIM_DEMO") == "1"}
	suite, reporter := GinkgoConfiguration()
	if run.demo {
		if suite.ParallelTotal > 1 {
			t.Fatal("HCP_SIM_DEMO requires a single Ginkgo process")
		}
		suite.Timeout = 0
	}
	filter, err := scenarioLabelFilter(os.Getenv("HCP_SIM_LANE"), suite.LabelFilter)
	if err != nil {
		t.Fatal(err)
	}
	suite.LabelFilter = filter
	if focus := os.Getenv("HCP_SIM_FOCUS"); focus != "" {
		suite.FocusStrings = []string{focus}
	}
	t.Logf("hcpsim selection: labels %q, focus %q", suite.LabelFilter, suite.FocusStrings)
	suite.FailOnEmpty = true
	ctrl.SetLogger(zap.New(zap.WriteTo(GinkgoWriter)))
	RegisterFailHandler(Fail)
	activeRun = run
	t.Cleanup(func() { activeRun = nil })
	RunSpecs(t, "HyperShift simulator", suite, reporter)
}

func scenarioLabelFilter(lane, requested string) (string, error) {
	var required string
	switch lane {
	case "", "base":
		required = "!workers && !aws-emulator"
	case "workers":
		required = "workers && !aws-emulator"
	case "aws":
		required = "aws-emulator && !workers"
	default:
		return "", fmt.Errorf("unknown HCP_SIM_LANE %q (expected base, workers, or aws)", lane)
	}
	if requested == "" {
		return required, nil
	}
	return required + " && (" + requested + ")", nil
}

func startScenario(ctx context.Context, scenario hcpsim.Scenario) (*hcpsim.Environment, *demoSession) {
	GinkgoHelper()
	run := activeRun
	AddReportEntry("hcpsim topology", scenario.Topology, ReportEntryVisibilityFailureOrVerbose)
	if scenario.HostedCluster != nil {
		AddReportEntry("hcpsim release input", scenario.HostedCluster.Spec.Release.Image, ReportEntryVisibilityFailureOrVerbose)
	}
	if len(scenario.CPOWorkloads) > 0 {
		names := make([]string, 0, len(scenario.CPOWorkloads))
		for _, workload := range scenario.CPOWorkloads {
			names = append(names, workload.Name())
		}
		AddReportEntry("hcpsim CPO workloads", names, ReportEntryVisibilityFailureOrVerbose)
	}
	started := time.Now()
	env, err := hcpsim.Start(ctx, run.config, scenario)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() error {
		if CurrentSpecReport().Failed() && env.CAPI.LogPath != "" {
			output, err := os.ReadFile(env.CAPI.LogPath)
			GinkgoWriter.Printf("CAPI logs (read error: %v):\n%s", err, output)
		}
		return env.Close()
	})
	AddReportEntry("hcpsim startup time", time.Since(started), ReportEntryVisibilityFailureOrVerbose)
	return env, run.startDemo(ctx, env)
}
