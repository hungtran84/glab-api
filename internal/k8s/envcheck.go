package k8s

import (
	"bytes"
	"context"
	"fmt"
	"path"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/remotecommand"
	"sigs.k8s.io/yaml"

	"github.com/hungtran84/glab-api/scenarios"
)

type scenarioEnvMeta struct {
	Environments []struct {
		Name string `yaml:"name"`
		Type string `yaml:"type"`
	} `yaml:"environments"`
	Checks []struct {
		Name        string `yaml:"name"`
		Environment string `yaml:"environment"`
		Script      string `yaml:"script"`
	} `yaml:"checks"`
}

// usesGenericChecks reports whether the scenario declares a non-kubernetes environment.
func usesGenericChecks(scenarioID string) (bool, scenarioEnvMeta) {
	var meta scenarioEnvMeta
	raw, err := scenarios.ReadFile(path.Join(scenarioID, "scenario.yaml"))
	if err != nil {
		return false, meta
	}
	if err := yaml.Unmarshal(raw, &meta); err != nil {
		return false, meta
	}
	for _, e := range meta.Environments {
		if e.Type != "" && e.Type != "kubernetes" {
			return true, meta
		}
	}
	return false, meta
}

// checkEnvironments runs the scenario check scripts inside the target environments.
func (s *ClusterStore) checkEnvironments(ctx context.Context, sess *Session, meta scenarioEnvMeta) (*CheckResult, error) {
	type check struct{ name, env, script string }
	var checks []check
	for _, c := range meta.Checks {
		script := c.Script
		if script == "" {
			script = "verify.sh"
		}
		checks = append(checks, check{c.Name, c.Environment, script})
	}
	if len(checks) == 0 {
		checks = append(checks, check{"verify", "", "verify.sh"})
	}
	result := &CheckResult{SessionID: sess.SessionID, ScenarioID: sess.ScenarioID}
	all := true
	for _, c := range checks {
		target := EnvironmentTarget{PodName: sess.ShellPodName, Container: "shell"}
		if len(sess.Environments) > 0 {
			target = sess.Environments[0]
			for _, e := range sess.Environments {
				if c.env != "" && e.Name == c.env {
					target = e
				}
			}
		}
		body, ok := scenarioFileContent(sess.ScenarioID, c.script)
		if !ok {
			all = false
			result.Checks = append(result.Checks, CheckItem{Name: c.name, Passed: false, Detail: "check script missing"})
			continue
		}
		shell := "bash"
		if target.Type == "database" {
			shell = "bash"
		}
		stdout, stderr, err := s.execScript(ctx, sess.Namespace, target.PodName, target.Container, shell, body)
		passed := err == nil
		detail := strings.TrimSpace(stdout)
		if !passed {
			if d := strings.TrimSpace(stderr); d != "" {
				detail = d
			} else if detail == "" {
				detail = "check did not pass"
			}
		}
		if detail == "" {
			if passed {
				detail = "passed"
			}
		}
		if len(detail) > 500 {
			detail = detail[:500]
		}
		if !passed {
			all = false
		}
		name := c.name
		if name == "" {
			name = c.script
		}
		result.Checks = append(result.Checks, CheckItem{Name: name, Passed: passed, Detail: detail})
	}
	result.Passed = all
	if all {
		result.Message = "Passed! All checks succeeded."
	} else {
		result.Message = "Not solved yet. Review the checks and try again."
	}
	return result, nil
}

func scenarioFileContent(id, file string) (string, bool) {
	raw, err := scenarios.ReadFile(path.Join(id, file))
	if err != nil {
		return "", false
	}
	return string(raw), true
}

func (s *ClusterStore) execScript(ctx context.Context, ns, pod, container, shell, script string) (string, string, error) {
	req := s.clientset.CoreV1().RESTClient().Post().
		Resource("pods").
		Name(pod).
		Namespace(ns).
		SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: container,
			Command:   []string{shell, "-s"},
			Stdin:     true,
			Stdout:    true,
			Stderr:    true,
		}, scheme.ParameterCodec)
	exec, err := remotecommand.NewSPDYExecutor(s.restCfg, "POST", req.URL())
	if err != nil {
		return "", "", fmt.Errorf("create executor: %w", err)
	}
	var stdout, stderr bytes.Buffer
	err = exec.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdin:  strings.NewReader(script),
		Stdout: &stdout,
		Stderr: &stderr,
	})
	return stdout.String(), stderr.String(), err
}
