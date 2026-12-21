package main

import (
	"context"
	"time"

	"github.com/zhaochy1990/stride/internal/api"
	"github.com/zhaochy1990/stride/internal/provider"
	"github.com/zhaochy1990/stride/internal/registry"
	"github.com/zhaochy1990/stride/internal/storage"
)

// workoutPushAdapter satisfies api.WorkoutPusher by resolving the user's bound
// watch provider via the registry (MySQL credential binding first, file-based
// config.json fallback — ADR 0010/0011) and delegating to the concrete adapter.
// Keeping it in the command layer keeps the api package free of provider/registry
// imports (ADR 0013/0018), mirroring providerLoginAdapter / providerInfoAdapter.
type workoutPushAdapter struct {
	store   *storage.Store
	delay   time.Duration
	dataDir string
}

func (a workoutPushAdapter) build(ctx context.Context, user string) (provider.Provider, provider.ProviderInfo, error) {
	name, err := registry.Resolve(ctx, a.store, a.dataDir, user)
	if err != nil {
		return nil, provider.ProviderInfo{}, err
	}
	p, err := registry.Build(name, a.store, a.delay)
	if err != nil {
		return nil, provider.ProviderInfo{}, err
	}
	return p, p.Info(), nil
}

func (a workoutPushAdapter) Info(ctx context.Context, user string) (provider.ProviderInfo, error) {
	_, info, err := a.build(ctx, user)
	return info, err
}

func (a workoutPushAdapter) PushRunWorkout(ctx context.Context, user string, w provider.RunWorkout) (string, error) {
	p, _, err := a.build(ctx, user)
	if err != nil {
		return "", err
	}
	return p.PushRunWorkout(ctx, user, w)
}

func (a workoutPushAdapter) PushStrengthWorkout(ctx context.Context, user string, w provider.StrengthWorkout) (string, error) {
	p, _, err := a.build(ctx, user)
	if err != nil {
		return "", err
	}
	return p.PushStrengthWorkout(ctx, user, w)
}

func (a workoutPushAdapter) WorkoutTargetAvailable(ctx context.Context, user, date, name string, targetOnly bool) (bool, error) {
	p, _, err := a.build(ctx, user)
	if err != nil {
		return false, err
	}
	reader, ok := p.(interface {
		WorkoutTargetAvailable(context.Context, string, string, string, bool) (bool, error)
	})
	if !ok {
		return false, nil
	}
	return reader.WorkoutTargetAvailable(ctx, user, date, name, targetOnly)
}

// DeleteWorkoutByID forwards the precise by-id deletion (Garmin) when the
// bound provider offers it; the api layer prefers this over the date+name
// sweep for pushed custom workouts.
func (a workoutPushAdapter) DeleteWorkoutByID(ctx context.Context, user, providerWorkoutID string) (bool, error) {
	p, _, err := a.build(ctx, user)
	if err != nil {
		return false, err
	}
	byID, ok := p.(provider.WorkoutDeleterByID)
	if !ok {
		// Sentinel lets the api layer fall back to the date+name sweep.
		return false, &provider.FeatureNotSupported{Provider: p.Info().Name, Capability: provider.CapDeleteWorkout}
	}
	return byID.DeleteWorkoutByID(ctx, user, providerWorkoutID)
}

var _ api.WorkoutPusher = workoutPushAdapter{}

func (a workoutPushAdapter) ClearCustomWorkout(ctx context.Context, user string, prior *storage.ScheduledWorkout) (bool, error) {
	p, info, err := a.build(ctx, user)
	if err != nil {
		return false, err
	}
	if prior.Provider == nil || *prior.Provider != info.Name || prior.Name == "" {
		return false, nil
	}
	if info.Name != "coros" {
		return false, nil
	}
	cleaner, ok := p.(interface {
		ClearCustomWorkout(context.Context, string, string, string, string) (bool, error)
	})
	if !ok {
		return false, nil
	}
	watchID := ""
	if prior.ProviderWorkoutID != nil {
		watchID = *prior.ProviderWorkoutID
	}
	return cleaner.ClearCustomWorkout(ctx, user, prior.Date, prior.Name, watchID)
}
