package planeval

import (
	"context"
	"errors"
	"strings"

	"github.com/zhaochy1990/stride/internal/storage"
)

type VersionRequirements struct {
	AgentVersion    string   `json:"agent_version"`
	RequiredEnv     []string `json:"required_env"`
	ConfiguredEnv   []string `json:"configured_env"`
	HasLaunchConfig bool     `json:"has_launch_config"`
}

func (s *Service) requirements(ctx context.Context, version string) (*VersionRequirements, *Error) {
	required, known := s.cfg.RequiredEnv[version]
	if !known {
		return nil, fail(422, "unknown_version_contract", "该版本尚未登记环境变量契约，请联系管理员配置后再启动。")
	}
	view := &VersionRequirements{AgentVersion: version, RequiredEnv: append([]string{}, required...), ConfiguredEnv: []string{}}
	config, err := s.store.PlanEvalLaunchConfigForVersion(ctx, version)
	if errors.Is(err, storage.ErrPlanEvalNotFound) || (err == nil && config.Replicas == 0) {
		return view, nil
	}
	if err != nil {
		return nil, s.internal(err)
	}
	env, err := s.secrets.Open(config.EnvCipher)
	if err != nil {
		return nil, s.internal(err)
	}
	view.HasLaunchConfig = true
	for _, name := range required {
		if strings.TrimSpace(env[name]) != "" {
			view.ConfiguredEnv = append(view.ConfiguredEnv, name)
		}
	}
	return view, nil
}

func (s *Service) validateRequiredEnv(ctx context.Context, version string, env map[string]string) *Error {
	if s.cfg.RequiredEnv == nil {
		return nil
	}
	view, e := s.requirements(ctx, version)
	if e != nil {
		return e
	}
	if view.HasLaunchConfig {
		configured := make(map[string]string, len(view.ConfiguredEnv))
		for _, name := range view.ConfiguredEnv {
			configured[name] = "configured"
		}
		return s.checkRequiredValues(version, configured, true)
	}
	return s.checkRequiredValues(version, env, false)
}

func (s *Service) checkRequiredValues(version string, env map[string]string, inherited bool) *Error {
	if s.cfg.RequiredEnv == nil {
		return nil
	}
	required, known := s.cfg.RequiredEnv[version]
	if !known {
		return fail(422, "unknown_version_contract", "该版本尚未登记环境变量契约，请联系管理员配置后再启动。")
	}
	var missing []string
	for _, name := range required {
		valid := strings.TrimSpace(env[name]) != ""
		if !valid {
			missing = append(missing, name)
		}
	}
	if len(missing) != 0 {
		detail := "缺少有效的必需环境变量：" + strings.Join(missing, ", ")
		if inherited {
			detail += "。请在任务详情清理该版本的 Deployment，然后重新配置。"
		}
		return fail(422, "missing_required_env", detail)
	}
	return nil
}
