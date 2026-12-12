package engine

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"

	"fuga/internal/config"
	"fuga/internal/provider"
	"fuga/internal/state"
)

type stageAgent struct {
	stage string
	role  provider.Role
	agent provider.Provider
}

// NewConfigured is shared by the CLI and remote actions. Both callers have
// already resolved the original repository and its trusted global settings.
func NewConfigured(cfg config.Config, opts ...func(*Options)) (*Engine, error) {
	e := New(cfg, nil, nil, opts...)
	e.opts.SkipConfigReload = true
	for _, target := range []struct {
		stage string
		role  provider.Role
		dest  *provider.Provider
	}{
		{state.StageDev, provider.RoleDev, &e.devProv},
		{state.StageReview, provider.RoleReview, &e.revProv},
		{state.StageDesign, provider.RoleDev, &e.designProv},
		{state.StageDesignReview, provider.RoleReview, &e.designRevProv},
	} {
		p, err := provider.NewFromConfig(target.role, cfg.StageProvider(target.stage))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", target.stage, err)
		}
		*target.dest = p
	}
	return e, nil
}

func (e *Engine) agents(design bool) []stageAgent {
	stages := []stageAgent{{state.StageDev, provider.RoleDev, e.devProv}, {state.StageReview, provider.RoleReview, e.revProv}}
	if design {
		stages = append(stages, stageAgent{state.StageDesign, provider.RoleDev, e.designProv}, stageAgent{state.StageDesignReview, provider.RoleReview, e.designRevProv})
	}
	return stages
}

func (e *Engine) validateRoleProviders() error {
	for _, a := range e.agents(true) {
		if err := provider.ValidateRoleAdmission(a.agent, a.role); err != nil {
			return newSafetyErr(CodeRoleNotAdmitted, a.stage+" provider failed role admission", err)
		}
	}
	return nil
}

// Probe does not use per-attempt effort or spend limits.
func sameProbe(a, b config.ProviderConfig) bool {
	a.Effort, b.Effort = "", ""
	a.MaxBudgetUSD, b.MaxBudgetUSD = 0, 0
	return reflect.DeepEqual(a, b)
}

func (e *Engine) ensureModelsAdmitted(ctx context.Context, taskDir string, st *state.TaskState, cfg config.Config, rebind bool) error {
	stages := e.agents(st.EnableDesignStage)
	old := st.Models
	frozen := old.Dev != nil || old.Review != nil || old.Design != nil || old.DesignReview != nil
	if frozen && !rebind {
		for _, a := range stages {
			prior := old.ForStage(a.stage)
			p := cfg.StageProvider(a.stage)
			if prior == nil || prior.CLI != a.agent.Name() || prior.RequestedModel != strings.TrimSpace(p.Model) ||
				prior.Upstream != nil && *prior.Upstream != strings.TrimSpace(p.Provider) {
				return newSafetyErr(CodeModelDrifted, fmt.Sprintf("%s agent differs from frozen task binding; use fuga resume %s --rebind-models to re-probe", a.stage, st.TaskID), provider.ErrModelIdentityDrifted)
			}
		}
		return nil
	}
	reject := func(code, reason, summary string, cause error) error {
		event := "admission_rejected"
		st.TaskStatus = state.TaskFailed
		if frozen {
			event = "rebind_rejected"
			st.TaskStatus = state.TaskWaitingUser
		}
		_ = e.commitState(taskDir, st, event, reason, "probe", summary)
		return newSafetyErr(code, summary, cause)
	}
	bindings := map[string]*state.ModelBinding{}
	var descriptions []string
	for _, a := range stages {
		p := cfg.StageProvider(a.stage)
		base := string(a.role)
		binding := bindings[base]
		if binding == nil || binding.CLI != a.agent.Name() || !sameProbe(p, cfg.StageProvider(base)) {
			id, err := e.runTrackedProbe(ctx, taskDir, st, cfg, a.stage, a.agent, filepath.Join(taskDir, "repo"), p.Model)
			if err != nil {
				return err
			}
			if strings.TrimSpace(id.MetadataSource) == "" || strings.TrimSpace(id.ActualModel) == "" || id.CLI != a.agent.Name() {
				return reject(CodeModelUnknown, state.ReasonModelIdentityUnknown, a.stage+" model identity unknown or missing trusted metadata", provider.ErrUnknownModelIdentity)
			}
			upstream := strings.TrimSpace(p.Provider)
			binding = &state.ModelBinding{CLI: id.CLI, Version: id.Version, RequestedModel: strings.TrimSpace(p.Model), Upstream: &upstream, ActualModel: id.ActualModel, MetadataSource: id.MetadataSource}
		}
		bindings[a.stage] = binding
		label := fmt.Sprintf("%s (%s)", binding.ActualModel, binding.CLI)
		if prior := old.ForStage(a.stage); prior != nil {
			label = fmt.Sprintf("%s (%s) -> %s", prior.ActualModel, prior.CLI, label)
		}
		descriptions = append(descriptions, a.stage+"="+label)
		if a.role == provider.RoleReview {
			author := state.StageDev
			if a.stage == state.StageDesignReview {
				author = state.StageDesign
			}
			if err := provider.AssertHeterogeneous(bindings[author].ActualModel, binding.ActualModel); err != nil {
				if errors.Is(err, provider.ErrSameModelIdentity) {
					return reject(CodeModelNotDistinct, state.ReasonModelsNotDistinct, author+" and "+a.stage+" resolved to the same underlying model", err)
				}
				return reject(CodeModelUnknown, state.ReasonModelIdentityUnknown, "failed heterogeneous model check", err)
			}
		}
	}
	// Publish all bindings together only after both pairs pass admission.
	st.Models = state.ModelsInfo{Dev: bindings[state.StageDev], Review: bindings[state.StageReview], Design: bindings[state.StageDesign], DesignReview: bindings[state.StageDesignReview]}
	summary := strings.Join(descriptions, ", ")
	if frozen {
		return e.commitState(taskDir, st, "models_rebound", state.ReasonModelsRebound, "probe", "rebound distinct models: "+summary)
	}
	return e.commitState(taskDir, st, "models_admitted", state.ReasonModelsAdmitted, "probe", "frozen distinct models: "+summary)
}
