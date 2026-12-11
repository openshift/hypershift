package observer

import (
	"context"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/pdbdrain"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	clusterapiv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1"
	clusterapi "sigs.k8s.io/cluster-api/api/core/v1beta2"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	"golang.org/x/time/rate"
)

const (
	maxDisruptionBudgets = 200
	maxWorkerRecords     = 500
	maxPodLists          = 20
	maxPodsPerBudget     = 500
)

func (o *observer) scan(ctx context.Context) hyperv1.DataPlaneDiagnosticsReportCheck {
	check := hyperv1.DataPlaneDiagnosticsReportCheck{Coverage: hyperv1.DataPlaneDiagnosticsReportCoverageUnavailable}
	// Limit requests to the guest API during each scan.
	limiter := rate.NewLimiter(5, 2)
	listGuest := func(list crclient.ObjectList, options ...crclient.ListOption) error {
		if err := limiter.Wait(ctx); err != nil {
			return err
		}
		return boundedList(ctx, o.guestReader, list, options...)
	}
	budgets := &policyv1.PodDisruptionBudgetList{}
	if err := listGuest(budgets, crclient.Limit(maxDisruptionBudgets)); err != nil {
		return check
	}

	coverage := hyperv1.DataPlaneDiagnosticsReportCoverageComplete
	if budgets.Continue != "" {
		coverage = hyperv1.DataPlaneDiagnosticsReportCoveragePartial
	}
	var candidates []*policyv1.PodDisruptionBudget
	for i := range budgets.Items {
		budget := &budgets.Items[i]
		if budget.Spec.Selector == nil || pdbdrain.IsPlatformNamespace(budget.Namespace, o.excludedNamespaces) {
			continue
		}
		switch pdbdrain.ClassifyPodDisruptionBudget(budget) {
		case pdbdrain.BudgetNotBlocking:
		case pdbdrain.BudgetUnknown:
			coverage = hyperv1.DataPlaneDiagnosticsReportCoveragePartial
		case pdbdrain.BudgetBlocking:
			candidates = append(candidates, budget)
		}
	}
	if len(candidates) == 0 {
		check.Coverage = coverage
		return check
	}

	customRules, err := o.hasCustomDrainRules(ctx)
	if err != nil {
		return check
	}
	if customRules {
		// Custom rules can suppress or delay eviction. Until the check can
		// evaluate them, it cannot confirm that an eviction would be attempted.
		check.Coverage = hyperv1.DataPlaneDiagnosticsReportCoveragePartial
		return check
	}

	nodes := &corev1.NodeList{}
	if err := listGuest(nodes, crclient.Limit(maxWorkerRecords)); err != nil {
		return check
	}
	machines, err := o.listWorkerMachines(ctx)
	if err != nil {
		return check
	}
	if nodes.Continue != "" || machines.Continue != "" {
		coverage = hyperv1.DataPlaneDiagnosticsReportCoveragePartial
	}
	workers := verifiedWorkers(nodes, machines)

	for i, budget := range candidates {
		if ctx.Err() != nil || i >= maxPodLists || len(check.Findings) >= hyperv1.DataPlaneDiagnosticsReportMaxFindings {
			coverage = hyperv1.DataPlaneDiagnosticsReportCoveragePartial
			break
		}
		selector, err := metav1.LabelSelectorAsSelector(budget.Spec.Selector)
		if err != nil {
			coverage = hyperv1.DataPlaneDiagnosticsReportCoveragePartial
			continue
		}
		pods := &corev1.PodList{}
		if err := listGuest(pods, crclient.InNamespace(budget.Namespace),
			crclient.MatchingLabelsSelector{Selector: selector}, crclient.Limit(maxPodsPerBudget)); err != nil {
			coverage = hyperv1.DataPlaneDiagnosticsReportCoveragePartial
			continue
		}
		if pods.Continue != "" {
			coverage = hyperv1.DataPlaneDiagnosticsReportCoveragePartial
		}
		for j := range pods.Items {
			pod := &pods.Items[j]
			if !pdbdrain.IsBlockingPod(budget, pod) {
				continue
			}
			if _, verified := workers[pod.Spec.NodeName]; !verified {
				coverage = hyperv1.DataPlaneDiagnosticsReportCoveragePartial
				continue
			}
			check.Findings = append(check.Findings, hyperv1.DataPlaneDiagnosticsReportFinding{
				Namespace: budget.Namespace,
				Name:      budget.Name,
			})
			break
		}
	}
	check.Coverage = coverage
	return check
}

func (o *observer) listWorkerMachines(ctx context.Context) (*clusterapi.MachineList, error) {
	options := []crclient.ListOption{crclient.InNamespace(o.hostedControlPlane.Namespace), crclient.Limit(maxWorkerRecords)}
	machines := &clusterapi.MachineList{}
	err := boundedList(ctx, o.managementReader, machines, options...)
	if err == nil {
		return machines, nil
	}
	if !meta.IsNoMatchError(err) && !apierrors.IsNotFound(err) {
		return nil, err
	}

	// Older management clusters may only serve the previous API version.
	legacyMachines := &clusterapiv1beta1.MachineList{}
	if err := boundedList(ctx, o.managementReader, legacyMachines, options...); err != nil {
		return nil, err
	}
	converted := &clusterapi.MachineList{}
	if err := clusterapiv1beta1.Convert_v1beta1_MachineList_To_v1beta2_MachineList(legacyMachines, converted, nil); err != nil {
		return nil, err
	}
	return converted, nil
}

func (o *observer) hasCustomDrainRules(ctx context.Context) (bool, error) {
	options := []crclient.ListOption{crclient.InNamespace(o.hostedControlPlane.Namespace), crclient.Limit(1)}
	rules := &clusterapi.MachineDrainRuleList{}
	err := boundedList(ctx, o.managementReader, rules, options...)
	if err == nil {
		return len(rules.Items) > 0 || rules.Continue != "", nil
	}
	if !meta.IsNoMatchError(err) && !apierrors.IsNotFound(err) {
		return false, err
	}

	// Older management clusters can serve only the previous version, or no
	// MachineDrainRule API at all.
	legacyRules := &clusterapiv1beta1.MachineDrainRuleList{}
	err = boundedList(ctx, o.managementReader, legacyRules, options...)
	if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
		return false, nil
	}
	return len(legacyRules.Items) > 0 || legacyRules.Continue != "", err
}

func boundedList(ctx context.Context, reader crclient.Reader, list crclient.ObjectList, options ...crclient.ListOption) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	return reader.List(ctx, list, options...)
}

// verifiedWorkers confirms the guest Node against one live Machine in the
// hosted control plane namespace. The result is only used for cluster-scoped
// findings as it does not establish which NodePool incarnation owns a Machine.
func verifiedWorkers(nodes *corev1.NodeList, machines *clusterapi.MachineList) map[string]struct{} {
	providerIDsByNode := make(map[string]string, len(machines.Items))
	for i := range machines.Items {
		machine := &machines.Items[i]
		nodeName := machine.Status.NodeRef.Name
		if nodeName == "" {
			continue
		}
		_, skipDrain := machine.Annotations[clusterapi.ExcludeNodeDrainingAnnotation]
		_, ambiguous := providerIDsByNode[nodeName]
		if ambiguous || !machine.DeletionTimestamp.IsZero() || skipDrain {
			// Even if another Machine names this Node it is not an unambiguous
			// worker for the purposes of the observation.
			providerIDsByNode[nodeName] = ""
			continue
		}
		providerIDsByNode[nodeName] = machine.Spec.ProviderID
	}

	verified := make(map[string]struct{}, len(nodes.Items))
	for i := range nodes.Items {
		node := &nodes.Items[i]
		if node.DeletionTimestamp.IsZero() && node.Spec.ProviderID != "" && node.Spec.ProviderID == providerIDsByNode[node.Name] {
			verified[node.Name] = struct{}{}
		}
	}
	return verified
}
