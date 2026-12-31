package k8s

import (
	"context"
	"github.com/hungtran84/glab-api/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/remotecommand"
)

var (
	// ErrNotFound indicates a LabSession was not found.
	ErrNotFound = errors.New("lab session not found")

	labSessionGVR = schema.GroupVersionResource{
		Group:    "lab.glab.io",
		Version:  "v1alpha1",
		Resource: "labsessions",
	}
)

// Session is the API view of a LabSession custom resource.
type Session struct {
	SessionID    string     `json:"sessionId"`
	ScenarioID   string     `json:"scenarioId"`
	User         string     `json:"user"`
	Status       string     `json:"status"`
	Namespace    string     `json:"namespace,omitempty"`
	ShellPodName string     `json:"shellPodName,omitempty"`
	Message      string     `json:"message,omitempty"`
	TTLSeconds   int32      `json:"ttlSeconds"`
	CreatedAt    time.Time  `json:"createdAt"`
	ExpiresAt    *time.Time `json:"expiresAt,omitempty"`
	Environments []EnvironmentTarget `json:"environments,omitempty"`
}

// EnvironmentTarget is where the terminal attaches for one environment.
type EnvironmentTarget struct {
	Name      string   `json:"name"`
	Type      string   `json:"type"`
	PodName   string   `json:"podName,omitempty"`
	Container string   `json:"container,omitempty"`
	Command   []string `json:"command,omitempty"`
	Ready     bool     `json:"ready,omitempty"`
}

// CheckItem describes one verification assertion for a scenario.
type CheckItem struct {
	Name   string `json:"name"`
	Passed bool   `json:"passed"`
	Detail string `json:"detail"`
}

// CheckResult is returned by POST /api/v1/labs/{id}/check.
type CheckResult struct {
	SessionID  string      `json:"sessionId"`
	ScenarioID string      `json:"scenarioId"`
	Passed     bool        `json:"passed"`
	Message    string      `json:"message"`
	Checks     []CheckItem `json:"checks"`
}

// SessionStore abstracts Kubernetes LabSession operations for easy testing.
type SessionStore interface {
	Create(ctx context.Context, user, scenarioID string) (*Session, error)
	Get(ctx context.Context, id string) (*Session, error)
	// List returns all LabSessions that still exist (including ones being deleted).
	List(ctx context.Context) ([]Session, error)
	Delete(ctx context.Context, id string) error
	TouchActivity(ctx context.Context, id string) error
	CheckScenario(ctx context.Context, id string) (*CheckResult, error)
	ExecShell(ctx context.Context, namespace, podName string, stdin io.Reader, stdout io.Writer, sizeQueue remotecommand.TerminalSizeQueue) error
	ExecTerminal(ctx context.Context, namespace, podName, container string, command []string, stdin io.Reader, stdout io.Writer, sizeQueue remotecommand.TerminalSizeQueue) error
}

// ClusterStore implements SessionStore using an in-cluster Kubernetes client.
type ClusterStore struct {
	restCfg   *rest.Config
	clientset *kubernetes.Clientset
	dynamic   dynamic.Interface
	namespace string
}

// NewInClusterStore builds a ClusterStore using the pod's ServiceAccount.
func NewInClusterStore(namespace string) (*ClusterStore, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("in-cluster config: %w", err)
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("kubernetes clientset: %w", err)
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("dynamic client: %w", err)
	}
	if namespace == "" {
		namespace = "glab-platform"
	}
	return &ClusterStore{
		restCfg:   cfg,
		clientset: cs,
		dynamic:   dyn,
		namespace: namespace,
	}, nil
}

func randomID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return "lab-" + hex.EncodeToString(b)
}

func (s *ClusterStore) Create(ctx context.Context, user, scenarioID string) (*Session, error) {
	ctx, span := telemetry.Tracer().Start(ctx, "k8s.labsession.create")
	span.SetAttributes(attribute.String("scenario_id", scenarioID), attribute.String("user_id", telemetry.SafeUserID(user)))
	defer span.End()
	id := randomID()
	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "lab.glab.io/v1alpha1",
			"kind":       "LabSession",
			"metadata": map[string]any{
				"name":      id,
				"namespace": s.namespace,
			},
			"spec": map[string]any{
				"user":               user,
				"scenario":           scenarioID,
				"ttlSeconds":         int64(7200),
				"idleTimeoutSeconds": int64(1800),
			},
		},
	}

	created, err := s.dynamic.Resource(labSessionGVR).Namespace(s.namespace).Create(ctx, obj, metav1.CreateOptions{})
	if err != nil {
		return nil, err
	}
	return unstructuredToSession(created), nil
}

func (s *ClusterStore) Get(ctx context.Context, id string) (*Session, error) {
	ctx, span := telemetry.Tracer().Start(ctx, "k8s.labsession.get")
	span.SetAttributes(attribute.String("labsession", id))
	defer span.End()
	obj, err := s.dynamic.Resource(labSessionGVR).Namespace(s.namespace).Get(ctx, id, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return unstructuredToSession(obj), nil
}

func (s *ClusterStore) List(ctx context.Context) ([]Session, error) {
	list, err := s.dynamic.Resource(labSessionGVR).Namespace(s.namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	out := make([]Session, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, *unstructuredToSession(&list.Items[i]))
	}
	return out, nil
}

func (s *ClusterStore) Delete(ctx context.Context, id string) error {
	err := s.dynamic.Resource(labSessionGVR).Namespace(s.namespace).Delete(ctx, id, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return ErrNotFound
	}
	return err
}

func (s *ClusterStore) TouchActivity(ctx context.Context, id string) error {
	patch := fmt.Sprintf(`{"status":{"lastActivityAt":%q}}`, time.Now().UTC().Format(time.RFC3339))
	_, err := s.dynamic.Resource(labSessionGVR).Namespace(s.namespace).Patch(
		ctx, id, types.MergePatchType, []byte(patch), metav1.PatchOptions{}, "status",
	)
	return err
}

func (s *ClusterStore) CheckScenario(ctx context.Context, id string) (*CheckResult, error) {
	sess, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if sess.Status != "Ready" || sess.Namespace == "" {
		return &CheckResult{
			SessionID:  sess.SessionID,
			ScenarioID: sess.ScenarioID,
			Passed:     false,
			Message:    "Lab session is not Ready yet",
		}, nil
	}

	if generic, meta := usesGenericChecks(sess.ScenarioID); generic {
		return s.checkEnvironments(ctx, sess, meta)
	}

	sec, err := s.clientset.CoreV1().Secrets(sess.Namespace).Get(ctx, "vc-vcluster", metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("read cluster credentials: %w", err)
	}
	vcCfg, err := clientcmd.RESTConfigFromKubeConfig(sec.Data["config"])
	if err != nil {
		return nil, fmt.Errorf("parse cluster credentials: %w", err)
	}
	vcClient, err := kubernetes.NewForConfig(vcCfg)
	if err != nil {
		return nil, fmt.Errorf("build cluster client: %w", err)
	}

	return verifyScenario(ctx, vcClient, sess)
}

func verifyCrashLoopDebug(ctx context.Context, vcClient *kubernetes.Clientset, sess *Session) (*CheckResult, error) {
	checks := make([]CheckItem, 0, 3)

	deploy, err := vcClient.AppsV1().Deployments("default").Get(ctx, "web-app", metav1.GetOptions{})
	if err != nil {
		return &CheckResult{
			SessionID:  sess.SessionID,
			ScenarioID: sess.ScenarioID,
			Passed:     false,
			Message:    "Deployment default/web-app not found",
			Checks: []CheckItem{
				{Name: "deployment_exists", Passed: false, Detail: err.Error()},
			},
		}, nil
	}

	envOK := false
	envVal := ""
	for _, c := range deploy.Spec.Template.Spec.Containers {
		if c.Name == "web-app" {
			for _, e := range c.Env {
				if e.Name == "APP_MODE" {
					envVal = e.Value
					if e.Value == "production" {
						envOK = true
					}
				}
			}
		}
	}
	checks = append(checks, CheckItem{
		Name:   "env_app_mode_production",
		Passed: envOK,
		Detail: fmt.Sprintf("APP_MODE=%q (expected production)", envVal),
	})

	availOK := deploy.Status.AvailableReplicas >= 1
	checks = append(checks, CheckItem{
		Name:   "deployment_available",
		Passed: availOK,
		Detail: fmt.Sprintf("availableReplicas=%d (expected >=1)", deploy.Status.AvailableReplicas),
	})

	pods, err := vcClient.CoreV1().Pods("default").List(ctx, metav1.ListOptions{LabelSelector: "app=web-app"})
	readyPod := false
	podDetail := "no pods found"
	if err == nil && len(pods.Items) > 0 {
		for _, p := range pods.Items {
			if p.Status.Phase == corev1.PodRunning {
				for _, cond := range p.Status.Conditions {
					if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
						readyPod = true
						podDetail = fmt.Sprintf("pod %s is Running and Ready", p.Name)
						break
					}
				}
			}
			if !readyPod {
				podDetail = fmt.Sprintf("pod %s phase=%s", p.Name, p.Status.Phase)
			}
		}
	}
	checks = append(checks, CheckItem{
		Name:   "pod_running_ready",
		Passed: readyPod,
		Detail: podDetail,
	})

	allPassed := envOK && availOK && readyPod
	msg := "Not solved yet. Check pod logs and fix APP_MODE on deploy/web-app."
	if allPassed {
		msg = "Passed! web-app is Running and Ready with APP_MODE=production."
	}

	return &CheckResult{
		SessionID:  sess.SessionID,
		ScenarioID: sess.ScenarioID,
		Passed:     allPassed,
		Message:    msg,
		Checks:     checks,
	}, nil
}

func (s *ClusterStore) ExecShell(
	ctx context.Context,
	namespace, podName string,
	stdin io.Reader,
	stdout io.Writer,
	sizeQueue remotecommand.TerminalSizeQueue,
) error {
	return s.ExecTerminal(ctx, namespace, podName, "shell", []string{"/bin/sh"}, stdin, stdout, sizeQueue)
}

// ExecTerminal opens an interactive exec with the given container and command.
func (s *ClusterStore) ExecTerminal(
	ctx context.Context,
	namespace, podName, container string,
	command []string,
	stdin io.Reader,
	stdout io.Writer,
	sizeQueue remotecommand.TerminalSizeQueue,
) error {
	req := s.clientset.CoreV1().RESTClient().Post().
		Resource("pods").
		Name(podName).
		Namespace(namespace).
		SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: container,
			Command:   command,
			Stdin:     true,
			Stdout:    true,
			Stderr:    true,
			TTY:       true,
		}, scheme.ParameterCodec)

	exec, err := remotecommand.NewSPDYExecutor(s.restCfg, "POST", req.URL())
	if err != nil {
		return fmt.Errorf("create spdy executor: %w", err)
	}

	return exec.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdin:             stdin,
		Stdout:            stdout,
		Stderr:            stdout,
		Tty:               true,
		TerminalSizeQueue: sizeQueue,
	})
}

func unstructuredToSession(obj *unstructured.Unstructured) *Session {
	scenario, _, _ := unstructured.NestedString(obj.Object, "spec", "scenario")
	user, _, _ := unstructured.NestedString(obj.Object, "spec", "user")
	ttl, _, _ := unstructured.NestedInt64(obj.Object, "spec", "ttlSeconds")
	if ttl == 0 {
		ttl = 7200
	}
	phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
	if phase == "" {
		phase = "Provisioning"
	}
	ns, _, _ := unstructured.NestedString(obj.Object, "status", "namespace")
	shellPod, _, _ := unstructured.NestedString(obj.Object, "status", "shellPodName")
	var envs []EnvironmentTarget
	if raw, ok, _ := unstructured.NestedSlice(obj.Object, "status", "environments"); ok {
		for _, item := range raw {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			t := EnvironmentTarget{}
			t.Name, _ = m["name"].(string)
			t.Type, _ = m["type"].(string)
			t.PodName, _ = m["podName"].(string)
			t.Container, _ = m["container"].(string)
			t.Ready, _ = m["ready"].(bool)
			if cmds, ok := m["command"].([]any); ok {
				for _, c := range cmds {
					if cs, ok := c.(string); ok {
						t.Command = append(t.Command, cs)
					}
				}
			}
			envs = append(envs, t)
		}
	}
	msg, _, _ := unstructured.NestedString(obj.Object, "status", "message")

	var expiresAt *time.Time
	if expStr, ok, _ := unstructured.NestedString(obj.Object, "status", "expiresAt"); ok && expStr != "" {
		if parsed, err := time.Parse(time.RFC3339, expStr); err == nil {
			expiresAt = &parsed
		}
	}

	return &Session{
		SessionID:    obj.GetName(),
		ScenarioID:   scenario,
		User:         user,
		Status:       phase,
		Namespace:    ns,
		ShellPodName: shellPod,
		Message:      msg,
		TTLSeconds:   int32(ttl),
		CreatedAt:    obj.GetCreationTimestamp().Time,
		ExpiresAt:    expiresAt,
		Environments: envs,
	}
}
