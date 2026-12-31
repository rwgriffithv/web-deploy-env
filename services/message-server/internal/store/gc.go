package store

import (
	"context"
	"errors"
)

const gcBatchSize = 100

// GcPolicy is the retention window subset passed from the settings store.
type GcPolicy struct {
	SoftDeleteRetentionDays        int
	DeliveryMaxAgeDays             int
	TombstoneDays                  int
	EmailJobRetentionDays          int
	GroupMembershipRetentionDays   int
	AudienceRetentionDays          int
	FanoutFailedRetentionDays      int
	ModerationHistoryRetentionDays int
}

// GcResult reports what one retention pass removed or cleared.
type GcResult struct {
	DeliveriesPurged          int `json:"deliveriesPurged"`
	MessagesPurged            int `json:"messagesPurged"`
	EmailJobsPurged           int `json:"emailJobsPurged"`
	AudiencesPurged           int `json:"audiencesPurged"`
	TombstonesCreated         int `json:"tombstonesCreated"`
	TombstonesPurged          int `json:"tombstonesPurged"`
	VerificationHashesCleared int `json:"verificationHashesCleared"`
	ModerationWarningsPurged  int `json:"moderationWarningsPurged"`
	ModerationEventsPurged    int `json:"moderationEventsPurged"`
}

// GcPass is one bounded pass over the fixed retention stage list. HasMore is
// internal continuation state and is never serialized on the wire.
type GcPass struct {
	Result  GcResult
	HasMore bool
}

type gcStage struct {
	enabled bool
	run     func(context.Context) (GcResult, bool, error)
}

func addGcResult(dest *GcResult, delta GcResult) {
	dest.DeliveriesPurged += delta.DeliveriesPurged
	dest.MessagesPurged += delta.MessagesPurged
	dest.EmailJobsPurged += delta.EmailJobsPurged
	dest.AudiencesPurged += delta.AudiencesPurged
	dest.TombstonesCreated += delta.TombstonesCreated
	dest.TombstonesPurged += delta.TombstonesPurged
	dest.VerificationHashesCleared += delta.VerificationHashesCleared
	dest.ModerationWarningsPurged += delta.ModerationWarningsPurged
	dest.ModerationEventsPurged += delta.ModerationEventsPurged
}

// RunGC applies one bounded pass over the fixed retention stage order. Each
// enabled stage executes at most one transactional step limited to 100 rows.
// The pass stops at maxBatches enabled stage steps. HasMore reports whether a
// later pass may still have work.
func (s *Store) RunGC(ctx context.Context, policy GcPolicy, now int64, maxBatches int) (GcPass, error) {
	if maxBatches <= 0 {
		return GcPass{}, errors.New("gc maxBatches must be positive")
	}
	softCutoff := now - int64(policy.SoftDeleteRetentionDays)*86400
	maxAgeEnabled := policy.DeliveryMaxAgeDays > 0
	maxAgeCutoff := now - int64(policy.DeliveryMaxAgeDays)*86400
	failedCutoff := now - int64(policy.FanoutFailedRetentionDays)*86400
	audienceCutoff := now - int64(policy.AudienceRetentionDays)*86400
	membershipCutoff := now - int64(policy.GroupMembershipRetentionDays)*86400
	emailCutoff := now - int64(policy.EmailJobRetentionDays)*86400
	moderationCutoff := now - int64(policy.ModerationHistoryRetentionDays)*86400

	stages := []gcStage{
		{
			enabled: policy.FanoutFailedRetentionDays > 0,
			run: func(ctx context.Context) (GcResult, bool, error) {
				return s.gcStageExpiredFailedFanout(ctx, failedCutoff, policy.TombstoneDays, now)
			},
		},
		{
			enabled: true,
			run: func(ctx context.Context) (GcResult, bool, error) {
				return s.gcStageDeliveryPurge(ctx, policy, softCutoff, maxAgeEnabled, maxAgeCutoff, now)
			},
		},
		{
			enabled: policy.AudienceRetentionDays > 0,
			run: func(ctx context.Context) (GcResult, bool, error) {
				return s.gcStageUnreferencedAudiences(ctx, audienceCutoff)
			},
		},
		{
			enabled: policy.GroupMembershipRetentionDays > 0,
			run: func(ctx context.Context) (GcResult, bool, error) {
				return s.gcStageMembershipIntervals(ctx, membershipCutoff, policy.FanoutFailedRetentionDays, now)
			},
		},
		{
			enabled: true,
			run: func(ctx context.Context) (GcResult, bool, error) {
				return s.gcStageEmptyThreads(ctx)
			},
		},
		{
			enabled: policy.GroupMembershipRetentionDays > 0,
			run: func(ctx context.Context) (GcResult, bool, error) {
				return s.gcStageSoftDeletedGroups(ctx, membershipCutoff)
			},
		},
		{
			enabled: policy.EmailJobRetentionDays > 0,
			run: func(ctx context.Context) (GcResult, bool, error) {
				return s.gcStageTerminalEmailJobs(ctx, emailCutoff)
			},
		},
		{
			enabled: true,
			run: func(ctx context.Context) (GcResult, bool, error) {
				return s.gcStageExpiredTombstones(ctx, now)
			},
		},
		{
			enabled: true,
			run: func(ctx context.Context) (GcResult, bool, error) {
				return s.gcStageExpiredVerificationHashes(ctx, now)
			},
		},
		{
			enabled: policy.ModerationHistoryRetentionDays > 0,
			run: func(ctx context.Context) (GcResult, bool, error) {
				return s.gcStageModerationWarnings(ctx, moderationCutoff)
			},
		},
		{
			enabled: policy.ModerationHistoryRetentionDays > 0,
			run: func(ctx context.Context) (GcResult, bool, error) {
				return s.gcStageModerationEvents(ctx, moderationCutoff)
			},
		},
	}

	pass := GcPass{}
	steps := 0
	stoppedEarly := false
	for _, stage := range stages {
		if !stage.enabled {
			continue
		}
		if steps >= maxBatches {
			stoppedEarly = true
			break
		}
		if err := ctx.Err(); err != nil {
			return pass, err
		}
		delta, full, err := stage.run(ctx)
		if err != nil {
			return pass, err
		}
		addGcResult(&pass.Result, delta)
		steps++
		if full {
			pass.HasMore = true
		}
	}
	if stoppedEarly {
		pass.HasMore = true
	}
	return pass, nil
}
