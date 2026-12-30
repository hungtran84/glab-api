package k8s

import (
	"context"
	"fmt"
	"strings"

	authv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

func verifyScenario(ctx context.Context, vcClient *kubernetes.Clientset, sess *Session) (*CheckResult, error) {
	switch sess.ScenarioID {
	case "k8s-crashloop-debug":
		return verifyCrashLoopDebug(ctx, vcClient, sess)
	case "cka-taints-affinity-multinode":
		return verifyTaintsAffinityMultinode(ctx, vcClient, sess)
	case "cka-node-drain-maintenance":
		return verifyNodeDrainMaintenance(ctx, vcClient, sess)
	case "cka-service-dns-fix":
		return verifyServiceDNSFix(ctx, vcClient, sess)
	case "cka-storage-configmap-emptydir":
		return verifyStorageConfigMapEmptyDir(ctx, vcClient, sess)
	case "cka-rolling-update-rollback":
		return verifyRollingUpdateRollback(ctx, vcClient, sess)
	case "cka-resource-quota-fix":
		return verifyResourceQuotaFix(ctx, vcClient, sess)
	case "cks-rbac-least-privilege":
		return verifyRBACLeastPrivilege(ctx, vcClient, sess)
	case "cks-networkpolicy-zero-trust":
		return verifyNetworkPolicyZeroTrust(ctx, vcClient, sess)
	case "cks-pod-security-hardening":
		return verifyPodSecurityHardening(ctx, vcClient, sess)
	case "cks-secrets-file-mount":
		return verifySecretsFileMount(ctx, vcClient, sess)
	case "cks-supply-chain-image-digest":
		return verifySupplyChainImageDigest(ctx, vcClient, sess)
	case "cks-rbac-cluster-audit":
		return verifyRBACClusterAudit(ctx, vcClient, sess)
	case "cks-multinode-isolation-taint":
		return verifyMultinodeIsolationTaint(ctx, vcClient, sess)
	default:
		return &CheckResult{
			SessionID:  sess.SessionID,
			ScenarioID: sess.ScenarioID,
			Passed:     false,
			Message:    "No verifier configured for scenario " + sess.ScenarioID,
		}, nil
	}
}

func isPodRunningReady(p corev1.Pod) bool {
	if p.Status.Phase != corev1.PodRunning {
		return false
	}
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func buildResult(sess *Session, checks []CheckItem, passMsg, failMsg string) *CheckResult {
	allPassed := len(checks) > 0
	for _, c := range checks {
		if !c.Passed {
			allPassed = false
			break
		}
	}
	msg := failMsg
	if allPassed {
		msg = passMsg
	}
	return &CheckResult{
		SessionID:  sess.SessionID,
		ScenarioID: sess.ScenarioID,
		Passed:     allPassed,
		Message:    msg,
		Checks:     checks,
	}
}

func canI(ctx context.Context, vcClient *kubernetes.Clientset, user, ns, group, resource, subresource, verb string) (bool, error) {
	sar, err := vcClient.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authv1.SubjectAccessReview{
		Spec: authv1.SubjectAccessReviewSpec{
			User: user,
			ResourceAttributes: &authv1.ResourceAttributes{
				Namespace:   ns,
				Verb:        verb,
				Group:       group,
				Resource:    resource,
				Subresource: subresource,
			},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		return false, err
	}
	return sar.Status.Allowed, nil
}

// 2. cka-taints-affinity-multinode
func verifyTaintsAffinityMultinode(ctx context.Context, vcClient *kubernetes.Clientset, sess *Session) (*CheckResult, error) {
	var checks []CheckItem

	node, err := vcClient.CoreV1().Nodes().Get(ctx, "node01", metav1.GetOptions{})
	labelOK := err == nil && node.Labels["disk"] == "ssd"
	labelDetail := "node01 not found"
	if err == nil {
		labelDetail = fmt.Sprintf("node01 label disk=%q (expected ssd)", node.Labels["disk"])
	}
	checks = append(checks, CheckItem{Name: "node01_label_disk_ssd", Passed: labelOK, Detail: labelDetail})

	deploy, err := vcClient.AppsV1().Deployments("scheduling").Get(ctx, "ml-worker", metav1.GetOptions{})
	if err != nil {
		checks = append(checks, CheckItem{Name: "deployment_exists", Passed: false, Detail: "scheduling/ml-worker not found"})
		return buildResult(sess, checks, "", "Deployment scheduling/ml-worker not found."), nil
	}

	tolOK := false
	for _, t := range deploy.Spec.Template.Spec.Tolerations {
		if t.Key == "workload" && t.Value == "gpu" && (t.Effect == "" || t.Effect == corev1.TaintEffectNoSchedule) {
			tolOK = true
			break
		}
	}
	checks = append(checks, CheckItem{Name: "toleration_gpu_noschedule", Passed: tolOK, Detail: fmt.Sprintf("toleration workload=gpu:NoSchedule present=%v", tolOK)})

	pods, _ := vcClient.CoreV1().Pods("scheduling").List(ctx, metav1.ListOptions{LabelSelector: "app=ml-worker"})
	scheduledOnNode01 := false
	podDetail := "no running pod found"
	if pods != nil {
		for _, p := range pods.Items {
			if isPodRunningReady(p) && p.Spec.NodeName == "node01" {
				scheduledOnNode01 = true
				podDetail = fmt.Sprintf("pod %s Running & Ready on %s", p.Name, p.Spec.NodeName)
				break
			}
			podDetail = fmt.Sprintf("pod %s phase=%s node=%q", p.Name, p.Status.Phase, p.Spec.NodeName)
		}
	}
	checks = append(checks, CheckItem{Name: "pod_running_on_node01", Passed: scheduledOnNode01, Detail: podDetail})

	return buildResult(sess, checks,
		"Passed! ml-worker tolerates the taint and is Running on node01.",
		"Not solved yet. Label node01 with disk=ssd and add the workload=gpu:NoSchedule toleration to scheduling/ml-worker."), nil
}

// 3. cka-node-drain-maintenance
func verifyNodeDrainMaintenance(ctx context.Context, vcClient *kubernetes.Clientset, sess *Session) (*CheckResult, error) {
	var checks []CheckItem

	n1, err1 := vcClient.CoreV1().Nodes().Get(ctx, "node01", metav1.GetOptions{})
	n1Unsched := err1 == nil && n1.Spec.Unschedulable
	checks = append(checks, CheckItem{Name: "node01_unschedulable", Passed: n1Unsched, Detail: fmt.Sprintf("node01 unschedulable=%v", n1Unsched)})

	n2, err2 := vcClient.CoreV1().Nodes().Get(ctx, "node02", metav1.GetOptions{})
	n2Sched := err2 == nil && !n2.Spec.Unschedulable
	checks = append(checks, CheckItem{Name: "node02_schedulable", Passed: n2Sched, Detail: fmt.Sprintf("node02 schedulable=%v", n2Sched)})

	deploy, err := vcClient.AppsV1().Deployments("maintenance").Get(ctx, "payments-api", metav1.GetOptions{})
	availOK := err == nil && deploy.Status.AvailableReplicas >= 2
	availDetail := "deployment not found"
	if err == nil {
		availDetail = fmt.Sprintf("availableReplicas=%d (expected >=2)", deploy.Status.AvailableReplicas)
	}
	checks = append(checks, CheckItem{Name: "payments_api_available", Passed: availOK, Detail: availDetail})

	pods, _ := vcClient.CoreV1().Pods("maintenance").List(ctx, metav1.ListOptions{LabelSelector: "app=payments-api"})
	onNode01, onNode02 := 0, 0
	if pods != nil {
		for _, p := range pods.Items {
			if p.DeletionTimestamp != nil || !isPodRunningReady(p) {
				continue
			}
			if p.Spec.NodeName == "node01" {
				onNode01++
			} else if p.Spec.NodeName == "node02" {
				onNode02++
			}
		}
	}
	movedOK := onNode01 == 0 && onNode02 >= 2
	checks = append(checks, CheckItem{
		Name:   "pods_evicted_to_node02",
		Passed: movedOK,
		Detail: fmt.Sprintf("running pods on node01=%d, node02=%d (expected 0 and >=2)", onNode01, onNode02),
	})

	return buildResult(sess, checks,
		"Passed! node01 is cordoned/drained and all payments-api replicas run on node02.",
		"Not solved yet. Drain node01 so payments-api pods move to node02."), nil
}

// 4. cka-service-dns-fix
func verifyServiceDNSFix(ctx context.Context, vcClient *kubernetes.Clientset, sess *Session) (*CheckResult, error) {
	var checks []CheckItem

	svc, err := vcClient.CoreV1().Services("shop").Get(ctx, "catalog-svc", metav1.GetOptions{})
	if err != nil {
		checks = append(checks, CheckItem{Name: "service_exists", Passed: false, Detail: "shop/catalog-svc not found"})
		return buildResult(sess, checks, "", "Service shop/catalog-svc not found."), nil
	}

	portOK := false
	portDetail := "no port 80 -> 8080 found"
	for _, p := range svc.Spec.Ports {
		if p.Port == 80 && p.TargetPort.IntValue() == 8080 {
			portOK = true
			portDetail = "port 80 -> targetPort 8080"
			break
		}
		portDetail = fmt.Sprintf("port %d -> targetPort %s", p.Port, p.TargetPort.String())
	}
	checks = append(checks, CheckItem{Name: "service_target_port_8080", Passed: portOK, Detail: portDetail})

	ep, err := vcClient.CoreV1().Endpoints("shop").Get(ctx, "catalog-svc", metav1.GetOptions{})
	epOK := false
	epDetail := "0 ready endpoints"
	if err == nil {
		for _, sub := range ep.Subsets {
			if len(sub.Addresses) > 0 {
				for _, p := range sub.Ports {
					if p.Port == 8080 {
						epOK = true
						epDetail = fmt.Sprintf("%d ready endpoint(s) on port 8080", len(sub.Addresses))
						break
					}
				}
			}
		}
	}
	checks = append(checks, CheckItem{Name: "service_has_ready_endpoints", Passed: epOK, Detail: epDetail})

	return buildResult(sess, checks,
		"Passed! catalog-svc routes port 80 to catalog-api on port 8080 with active endpoints.",
		"Not solved yet. Fix shop/catalog-svc selector and targetPort 8080."), nil
}

// 5. cka-storage-configmap-emptydir
func verifyStorageConfigMapEmptyDir(ctx context.Context, vcClient *kubernetes.Clientset, sess *Session) (*CheckResult, error) {
	var checks []CheckItem

	cm, err := vcClient.CoreV1().ConfigMaps("storage-lab").Get(ctx, "app-config", metav1.GetOptions{})
	cmOK := err == nil && cm.Data["APP_ENV"] == "staging" && cm.Data["LOG_DIR"] == "/var/log/app"
	cmDetail := "ConfigMap storage-lab/app-config not found"
	if err == nil {
		cmDetail = fmt.Sprintf("APP_ENV=%q LOG_DIR=%q", cm.Data["APP_ENV"], cm.Data["LOG_DIR"])
	}
	checks = append(checks, CheckItem{Name: "configmap_app_config", Passed: cmOK, Detail: cmDetail})

	deploy, err := vcClient.AppsV1().Deployments("storage-lab").Get(ctx, "log-processor", metav1.GetOptions{})
	if err != nil {
		checks = append(checks, CheckItem{Name: "deployment_exists", Passed: false, Detail: "storage-lab/log-processor not found"})
		return buildResult(sess, checks, "", "Deployment storage-lab/log-processor not found."), nil
	}

	cmVolName := ""
	emptyDirVolName := ""
	for _, v := range deploy.Spec.Template.Spec.Volumes {
		if v.ConfigMap != nil && v.ConfigMap.Name == "app-config" {
			cmVolName = v.Name
		}
		if v.EmptyDir != nil && v.Name == "shared-logs" {
			emptyDirVolName = v.Name
		}
	}

	writerCM, writerEmpty, readerEmpty := false, false, false
	for _, c := range deploy.Spec.Template.Spec.Containers {
		if c.Name == "writer" {
			for _, m := range c.VolumeMounts {
				if cmVolName != "" && m.Name == cmVolName && m.MountPath == "/etc/app" && m.ReadOnly {
					writerCM = true
				}
				if emptyDirVolName != "" && m.Name == emptyDirVolName && m.MountPath == "/var/log/app" {
					writerEmpty = true
				}
			}
		}
		if c.Name == "reader" {
			for _, m := range c.VolumeMounts {
				if emptyDirVolName != "" && m.Name == emptyDirVolName && m.MountPath == "/logs" && m.ReadOnly {
					readerEmpty = true
				}
			}
		}
	}
	checks = append(checks, CheckItem{Name: "writer_configmap_mount", Passed: writerCM, Detail: fmt.Sprintf("app-config mounted readOnly at /etc/app=%v", writerCM)})
	checks = append(checks, CheckItem{Name: "shared_emptydir_mounts", Passed: writerEmpty && readerEmpty, Detail: fmt.Sprintf("writer(/var/log/app)=%v reader(/logs ro)=%v", writerEmpty, readerEmpty)})

	availOK := deploy.Status.AvailableReplicas >= 1
	checks = append(checks, CheckItem{Name: "deployment_available", Passed: availOK, Detail: fmt.Sprintf("availableReplicas=%d", deploy.Status.AvailableReplicas)})

	return buildResult(sess, checks,
		"Passed! ConfigMap and shared emptyDir sidecar are mounted and Running.",
		"Not solved yet. Check ConfigMap app-config and the writer/reader volume mounts."), nil
}

// 6. cka-rolling-update-rollback
func verifyRollingUpdateRollback(ctx context.Context, vcClient *kubernetes.Clientset, sess *Session) (*CheckResult, error) {
	var checks []CheckItem

	deploy, err := vcClient.AppsV1().Deployments("releases").Get(ctx, "portal", metav1.GetOptions{})
	if err != nil {
		checks = append(checks, CheckItem{Name: "deployment_exists", Passed: false, Detail: "releases/portal not found"})
		return buildResult(sess, checks, "", "Deployment releases/portal not found."), nil
	}

	img := ""
	if len(deploy.Spec.Template.Spec.Containers) > 0 {
		img = deploy.Spec.Template.Spec.Containers[0].Image
	}
	imgOK := img == "busybox:1.36"
	checks = append(checks, CheckItem{Name: "image_busybox_136", Passed: imgOK, Detail: fmt.Sprintf("image=%q (expected busybox:1.36)", img)})

	replicas := int32(0)
	if deploy.Spec.Replicas != nil {
		replicas = *deploy.Spec.Replicas
	}
	repOK := replicas == 2 && deploy.Status.AvailableReplicas == 2
	checks = append(checks, CheckItem{Name: "two_available_replicas", Passed: repOK, Detail: fmt.Sprintf("spec.replicas=%d availableReplicas=%d (expected 2 and 2)", replicas, deploy.Status.AvailableReplicas)})

	return buildResult(sess, checks,
		"Passed! portal is updated to busybox:1.36 with 2 healthy replicas.",
		"Not solved yet. Fix the portal image to busybox:1.36 and scale to 2 replicas."), nil
}

// 7. cka-resource-quota-fix
func verifyResourceQuotaFix(ctx context.Context, vcClient *kubernetes.Clientset, sess *Session) (*CheckResult, error) {
	var checks []CheckItem

	rq, err := vcClient.CoreV1().ResourceQuotas("finance").Get(ctx, "finance-quota", metav1.GetOptions{})
	rqOK := false
	rqDetail := "ResourceQuota finance/finance-quota not found"
	if err == nil {
		maxCPU := resource.MustParse("300m")
		curCPU := rq.Spec.Hard[corev1.ResourceRequestsCPU]
		rqOK = curCPU.Cmp(maxCPU) <= 0 && !curCPU.IsZero()
		rqDetail = fmt.Sprintf("finance-quota requests.cpu=%s (must remain <=300m)", curCPU.String())
	}
	checks = append(checks, CheckItem{Name: "resource_quota_intact", Passed: rqOK, Detail: rqDetail})

	deploy, err := vcClient.AppsV1().Deployments("finance").Get(ctx, "ledger", metav1.GetOptions{})
	availOK := err == nil && deploy.Status.AvailableReplicas == 2
	availDetail := "deployment not found"
	if err == nil {
		availDetail = fmt.Sprintf("availableReplicas=%d (expected 2)", deploy.Status.AvailableReplicas)
	}
	checks = append(checks, CheckItem{Name: "ledger_two_replicas_ready", Passed: availOK, Detail: availDetail})

	return buildResult(sess, checks,
		"Passed! ledger fits within finance-quota with 2 Running replicas.",
		"Not solved yet. Keep finance-quota intact and lower ledger CPU/memory requests so 2 replicas run."), nil
}

// 8. cks-rbac-least-privilege
func verifyRBACLeastPrivilege(ctx context.Context, vcClient *kubernetes.Clientset, sess *Session) (*CheckResult, error) {
	var checks []CheckItem
	user := "system:serviceaccount:audit-team:ci-viewer"

	getPods, _ := canI(ctx, vcClient, user, "audit-team", "", "pods", "", "get")
	listPods, _ := canI(ctx, vcClient, user, "audit-team", "", "pods", "", "list")
	getLogs, _ := canI(ctx, vcClient, user, "audit-team", "", "pods", "log", "get")
	checks = append(checks, CheckItem{
		Name:   "allow_read_pods_and_logs",
		Passed: getPods && listPods && getLogs,
		Detail: fmt.Sprintf("get pods=%v, list pods=%v, get pods/log=%v", getPods, listPods, getLogs),
	})

	listSecrets, _ := canI(ctx, vcClient, user, "audit-team", "", "secrets", "", "list")
	deletePods, _ := canI(ctx, vcClient, user, "audit-team", "", "pods", "", "delete")
	checks = append(checks, CheckItem{
		Name:   "deny_secrets_and_delete",
		Passed: !listSecrets && !deletePods,
		Detail: fmt.Sprintf("list secrets=%v (want false), delete pods=%v (want false)", listSecrets, deletePods),
	})

	sa, err := vcClient.CoreV1().ServiceAccounts("audit-team").Get(ctx, "default", metav1.GetOptions{})
	saOK := err == nil && sa.AutomountServiceAccountToken != nil && !*sa.AutomountServiceAccountToken
	checks = append(checks, CheckItem{
		Name:   "default_sa_automount_disabled",
		Passed: saOK,
		Detail: fmt.Sprintf("audit-team/default automountServiceAccountToken=false: %v", saOK),
	})

	return buildResult(sess, checks,
		"Passed! ci-viewer has least-privilege read access and default SA automount is disabled.",
		"Not solved yet. Tighten Role/ci-role to pods & pods/log read-only and disable default SA token automount."), nil
}

// 9. cks-networkpolicy-zero-trust
func verifyNetworkPolicyZeroTrust(ctx context.Context, vcClient *kubernetes.Clientset, sess *Session) (*CheckResult, error) {
	var checks []CheckItem

	deny, err := vcClient.NetworkingV1().NetworkPolicies("payments").Get(ctx, "default-deny-ingress", metav1.GetOptions{})
	denyOK := false
	if err == nil && len(deny.Spec.PodSelector.MatchLabels) == 0 && len(deny.Spec.PodSelector.MatchExpressions) == 0 && len(deny.Spec.Ingress) == 0 {
		for _, pt := range deny.Spec.PolicyTypes {
			if pt == networkingv1.PolicyTypeIngress {
				denyOK = true
			}
		}
	}
	checks = append(checks, CheckItem{Name: "default_deny_ingress_policy", Passed: denyOK, Detail: fmt.Sprintf("payments/default-deny-ingress valid=%v", denyOK)})

	allow, err := vcClient.NetworkingV1().NetworkPolicies("payments").Get(ctx, "allow-frontend-to-db", metav1.GetOptions{})
	allowOK := false
	if err == nil && allow.Spec.PodSelector.MatchLabels["app"] == "db" && len(allow.Spec.Ingress) == 1 {
		rule := allow.Spec.Ingress[0]
		fromFrontend := len(rule.From) == 1 && rule.From[0].PodSelector != nil && rule.From[0].PodSelector.MatchLabels["app"] == "frontend"
		port5432 := len(rule.Ports) == 1 && rule.Ports[0].Port != nil && rule.Ports[0].Port.IntValue() == 5432
		allowOK = fromFrontend && port5432
	}
	checks = append(checks, CheckItem{Name: "allow_frontend_to_db_5432", Passed: allowOK, Detail: fmt.Sprintf("payments/allow-frontend-to-db valid=%v", allowOK)})

	return buildResult(sess, checks,
		"Passed! Zero-trust ingress policies are configured for payments.",
		"Not solved yet. Create default-deny-ingress and allow-frontend-to-db (port 5432) in namespace payments."), nil
}

// 10. cks-pod-security-hardening
func verifyPodSecurityHardening(ctx context.Context, vcClient *kubernetes.Clientset, sess *Session) (*CheckResult, error) {
	var checks []CheckItem

	ns, err := vcClient.CoreV1().Namespaces().Get(ctx, "secure-app", metav1.GetOptions{})
	pssOK := err == nil && ns.Labels["pod-security.kubernetes.io/enforce"] == "restricted"
	checks = append(checks, CheckItem{Name: "namespace_pss_restricted", Passed: pssOK, Detail: fmt.Sprintf("pod-security.kubernetes.io/enforce=restricted: %v", pssOK)})

	deploy, err := vcClient.AppsV1().Deployments("secure-app").Get(ctx, "api-server", metav1.GetOptions{})
	if err != nil {
		checks = append(checks, CheckItem{Name: "deployment_exists", Passed: false, Detail: "secure-app/api-server not found"})
		return buildResult(sess, checks, "", "Deployment secure-app/api-server not found."), nil
	}

	ps := deploy.Spec.Template.Spec.SecurityContext
	var cs *corev1.SecurityContext
	if len(deploy.Spec.Template.Spec.Containers) > 0 {
		cs = deploy.Spec.Template.Spec.Containers[0].SecurityContext
	}
	nonRoot := (ps != nil && ps.RunAsNonRoot != nil && *ps.RunAsNonRoot) || (cs != nil && cs.RunAsNonRoot != nil && *cs.RunAsNonRoot)
	seccomp := (ps != nil && ps.SeccompProfile != nil && ps.SeccompProfile.Type == corev1.SeccompProfileTypeRuntimeDefault) ||
		(cs != nil && cs.SeccompProfile != nil && cs.SeccompProfile.Type == corev1.SeccompProfileTypeRuntimeDefault)
	noPrivEsc := cs != nil && cs.AllowPrivilegeEscalation != nil && !*cs.AllowPrivilegeEscalation
	roRoot := cs != nil && cs.ReadOnlyRootFilesystem != nil && *cs.ReadOnlyRootFilesystem
	dropAll := false
	if cs != nil && cs.Capabilities != nil {
		for _, cap := range cs.Capabilities.Drop {
			if strings.EqualFold(string(cap), "ALL") {
				dropAll = true
			}
		}
	}
	hardenedOK := nonRoot && seccomp && noPrivEsc && roRoot && dropAll
	checks = append(checks, CheckItem{
		Name:   "security_context_hardened",
		Passed: hardenedOK,
		Detail: fmt.Sprintf("nonRoot=%v seccomp=%v noPrivEsc=%v roRoot=%v dropALL=%v", nonRoot, seccomp, noPrivEsc, roRoot, dropAll),
	})

	availOK := deploy.Status.AvailableReplicas >= 1
	checks = append(checks, CheckItem{Name: "deployment_available", Passed: availOK, Detail: fmt.Sprintf("availableReplicas=%d", deploy.Status.AvailableReplicas)})

	return buildResult(sess, checks,
		"Passed! Namespace enforces restricted PSS and api-server is hardened and Running.",
		"Not solved yet. Label secure-app with restricted PSS and harden api-server securityContext."), nil
}

// 11. cks-secrets-file-mount
func verifySecretsFileMount(ctx context.Context, vcClient *kubernetes.Clientset, sess *Session) (*CheckResult, error) {
	var checks []CheckItem

	sec, err := vcClient.CoreV1().Secrets("vault-lab").Get(ctx, "db-credentials", metav1.GetOptions{})
	secOK := err == nil && string(sec.Data["password"]) == "S3cur3P@ss!"
	checks = append(checks, CheckItem{Name: "secret_db_credentials", Passed: secOK, Detail: fmt.Sprintf("vault-lab/db-credentials password set=%v", secOK)})

	deploy, err := vcClient.AppsV1().Deployments("vault-lab").Get(ctx, "billing", metav1.GetOptions{})
	if err != nil {
		checks = append(checks, CheckItem{Name: "deployment_exists", Passed: false, Detail: "vault-lab/billing not found"})
		return buildResult(sess, checks, "", "Deployment vault-lab/billing not found."), nil
	}

	hasPlainEnv := false
	for _, c := range deploy.Spec.Template.Spec.Containers {
		for _, e := range c.Env {
			if e.Name == "DB_PASSWORD" {
				hasPlainEnv = true
			}
		}
	}
	checks = append(checks, CheckItem{Name: "no_plaintext_env", Passed: !hasPlainEnv, Detail: fmt.Sprintf("DB_PASSWORD env removed=%v", !hasPlainEnv)})

	secVolName := ""
	for _, v := range deploy.Spec.Template.Spec.Volumes {
		if v.Secret != nil && v.Secret.SecretName == "db-credentials" {
			secVolName = v.Name
		}
	}
	mountedRO := false
	for _, c := range deploy.Spec.Template.Spec.Containers {
		for _, m := range c.VolumeMounts {
			if secVolName != "" && m.Name == secVolName && m.MountPath == "/etc/secrets" && m.ReadOnly {
				mountedRO = true
			}
		}
	}
	checks = append(checks, CheckItem{Name: "secret_mounted_readonly", Passed: mountedRO, Detail: fmt.Sprintf("db-credentials mounted readOnly at /etc/secrets=%v", mountedRO)})

	availOK := deploy.Status.AvailableReplicas >= 1
	checks = append(checks, CheckItem{Name: "deployment_available", Passed: availOK, Detail: fmt.Sprintf("availableReplicas=%d", deploy.Status.AvailableReplicas)})

	return buildResult(sess, checks,
		"Passed! Credentials moved to db-credentials and mounted read-only.",
		"Not solved yet. Create db-credentials, remove DB_PASSWORD env var, and mount it read-only at /etc/secrets."), nil
}

// 12. cks-supply-chain-image-digest
func verifySupplyChainImageDigest(ctx context.Context, vcClient *kubernetes.Clientset, sess *Session) (*CheckResult, error) {
	var checks []CheckItem

	deploy, err := vcClient.AppsV1().Deployments("supply-chain").Get(ctx, "checkout", metav1.GetOptions{})
	if err != nil {
		checks = append(checks, CheckItem{Name: "checkout_exists", Passed: false, Detail: "supply-chain/checkout not found"})
		return buildResult(sess, checks, "", "Deployment supply-chain/checkout not found."), nil
	}

	img := ""
	if len(deploy.Spec.Template.Spec.Containers) > 0 {
		img = deploy.Spec.Template.Spec.Containers[0].Image
	}
	pinnedOK := strings.Contains(img, "@sha256:")
	checks = append(checks, CheckItem{Name: "checkout_pinned_digest", Passed: pinnedOK, Detail: fmt.Sprintf("image=%q (must contain @sha256:)", img)})

	availOK := deploy.Status.AvailableReplicas >= 1
	checks = append(checks, CheckItem{Name: "checkout_available", Passed: availOK, Detail: fmt.Sprintf("availableReplicas=%d", deploy.Status.AvailableReplicas)})

	_, legacyErr := vcClient.AppsV1().Deployments("supply-chain").Get(ctx, "legacy-tool", metav1.GetOptions{})
	legacyGone := apierrors.IsNotFound(legacyErr)
	checks = append(checks, CheckItem{Name: "legacy_tool_deleted", Passed: legacyGone, Detail: fmt.Sprintf("legacy-tool deleted=%v", legacyGone)})

	return buildResult(sess, checks,
		"Passed! checkout is pinned to an immutable digest and legacy-tool is removed.",
		"Not solved yet. Pin supply-chain/checkout to @sha256:... and delete legacy-tool."), nil
}

// 13. cks-rbac-cluster-audit
func verifyRBACClusterAudit(ctx context.Context, vcClient *kubernetes.Clientset, sess *Session) (*CheckResult, error) {
	var checks []CheckItem

	_, crbErr := vcClient.RbacV1().ClusterRoleBindings().Get(ctx, "dev-cluster-admin", metav1.GetOptions{})
	crbGone := apierrors.IsNotFound(crbErr)
	checks = append(checks, CheckItem{Name: "cluster_admin_binding_deleted", Passed: crbGone, Detail: fmt.Sprintf("dev-cluster-admin deleted=%v", crbGone)})

	user := "system:serviceaccount:dev-ops:dev-bot"
	clusterSecrets, _ := canI(ctx, vcClient, user, "", "", "secrets", "", "list")
	checks = append(checks, CheckItem{Name: "deny_cluster_secrets", Passed: !clusterSecrets, Detail: fmt.Sprintf("cluster-wide list secrets=%v (want false)", clusterSecrets)})

	nsPodsGet, _ := canI(ctx, vcClient, user, "dev-ops", "", "pods", "", "get")
	nsPodsList, _ := canI(ctx, vcClient, user, "dev-ops", "", "pods", "", "list")
	checks = append(checks, CheckItem{Name: "allow_devops_pods_read", Passed: nsPodsGet && nsPodsList, Detail: fmt.Sprintf("dev-ops get=%v list=%v", nsPodsGet, nsPodsList)})

	return buildResult(sess, checks,
		"Passed! cluster-admin revoked and dev-bot scoped to read-only pods in dev-ops.",
		"Not solved yet. Delete dev-cluster-admin and grant dev-bot get/list pods in dev-ops."), nil
}

// 14. cks-multinode-isolation-taint
func verifyMultinodeIsolationTaint(ctx context.Context, vcClient *kubernetes.Clientset, sess *Session) (*CheckResult, error) {
	var checks []CheckItem

	n1, err := vcClient.CoreV1().Nodes().Get(ctx, "node01", metav1.GetOptions{})
	taintOK, labelOK := false, false
	if err == nil {
		labelOK = n1.Labels["security-zone"] == "restricted"
		for _, t := range n1.Spec.Taints {
			if t.Key == "security" && t.Value == "high" && t.Effect == corev1.TaintEffectNoSchedule {
				taintOK = true
			}
		}
	}
	checks = append(checks, CheckItem{Name: "node01_taint_and_label", Passed: taintOK && labelOK, Detail: fmt.Sprintf("taint security=high:NoSchedule=%v, label security-zone=restricted=%v", taintOK, labelOK)})

	vpDeploy, err := vcClient.AppsV1().Deployments("sec-isolation").Get(ctx, "vault-proxy", metav1.GetOptions{})
	vpNonRoot := false
	if err == nil {
		ps := vpDeploy.Spec.Template.Spec.SecurityContext
		var cs *corev1.SecurityContext
		if len(vpDeploy.Spec.Template.Spec.Containers) > 0 {
			cs = vpDeploy.Spec.Template.Spec.Containers[0].SecurityContext
		}
		vpNonRoot = (ps != nil && ps.RunAsNonRoot != nil && *ps.RunAsNonRoot) || (cs != nil && cs.RunAsNonRoot != nil && *cs.RunAsNonRoot)
	}
	checks = append(checks, CheckItem{Name: "vault_proxy_non_root", Passed: vpNonRoot, Detail: fmt.Sprintf("runAsNonRoot=%v", vpNonRoot)})

	vpPods, _ := vcClient.CoreV1().Pods("sec-isolation").List(ctx, metav1.ListOptions{LabelSelector: "app=vault-proxy"})
	vpOnNode01 := false
	if vpPods != nil {
		for _, p := range vpPods.Items {
			if isPodRunningReady(p) && p.Spec.NodeName == "node01" {
				vpOnNode01 = true
			}
		}
	}
	checks = append(checks, CheckItem{Name: "vault_proxy_on_node01", Passed: vpOnNode01, Detail: fmt.Sprintf("vault-proxy Running on node01=%v", vpOnNode01)})

	pwPods, _ := vcClient.CoreV1().Pods("sec-isolation").List(ctx, metav1.ListOptions{LabelSelector: "app=public-web"})
	pwOnCP := false
	if pwPods != nil {
		for _, p := range pwPods.Items {
			if isPodRunningReady(p) && p.Spec.NodeName == "controlplane" {
				pwOnCP = true
			}
		}
	}
	checks = append(checks, CheckItem{Name: "public_web_on_controlplane", Passed: pwOnCP, Detail: fmt.Sprintf("public-web Running on controlplane=%v", pwOnCP)})

	return buildResult(sess, checks,
		"Passed! Sensitive vault-proxy is isolated on tainted node01 and public-web stays on controlplane.",
		"Not solved yet. Taint/label node01 and schedule non-root vault-proxy onto node01."), nil
}
