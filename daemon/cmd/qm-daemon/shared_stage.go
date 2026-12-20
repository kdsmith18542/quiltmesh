package main

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/governor"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/reciprocity"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/relaywire"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedflow"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednet"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharednode"
	"github.com/kdsmith18542/quiltmesh/daemon/internal/sharedproto"
)

// runSharedStageDonorSession runs one pipeline-stage donor session through
// the shared HTTPS relay. The stage graph and weights were verified against
// the signed manifest descriptor at startup; each execution is admitted and
// metered by the governor and runs in the separate qm-stage-exec process.
func runSharedStageDonorSession(ctx context.Context, plan *sharedDonorPlan, gov governor.Controller,
	guards func() governor.GuardState, donorKey ed25519.PrivateKey, ledger *reciprocity.Ledger, portable *portableReceipts, httpClient *http.Client) error {
	if ctx == nil || plan == nil || plan.StageRunner == nil || gov == nil || guards == nil || len(donorKey) != ed25519.PrivateKeySize {
		return errors.New("shared stage donor session misconfigured")
	}
	parentCtx, cancelSession := context.WithCancel(ctx)
	defer cancelSession()
	// Cancel the stage peer immediately if Shared mode/resource is disabled
	// while waiting for a request.
	go func() {
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-parentCtx.Done():
				return
			case <-ticker.C:
				if !sharedDonorActive(gov.Envelope(), plan.Resource) {
					cancelSession()
					return
				}
			}
		}
	}()
	peer, err := sharednet.OpenPeer(parentCtx, sharednet.PeerConfig{
		RelayURL: plan.RelayURL, RelayTicket: plan.RelayTicket, SessionID: plan.SessionID,
		Role: relaywire.RoleDonor, Mode: sharedflow.ModePipeline, HTTP: httpClient,
	})
	if err != nil {
		return err
	}
	defer peer.Close()
	maxBatch := plan.MaxBatchTokens
	if maxBatch > 4096 {
		maxBatch = 4096
	}
	nowFn := time.Now
	_, err = sharednode.ServeStageDonor(parentCtx, peer, sharednode.StageDonor{
		Manifest:       plan.Manifest,
		Stage:          plan.Stage,
		Tensor:         plan.StageRunner.EchoInput(),
		ValidateInput:  plan.StageRunner.ValidateInput,
		ValidateInputs: plan.StageRunner.ValidateInputs,
		Compression:    plan.Compression,
		MaxBatch:       maxBatch,
		Budget:         sharedproto.Budget{WindowMs: 10000, MaxBurstMs: 250},
		Now:            nowFn,
		DonorKey:       donorKey,
		Queue:          plan.Queue,
		Admit: func(offer *sharedproto.Message) (*sharednode.DonorGrant, sharedproto.ErrorCode) {
			if offer.ContextLen > plan.MaxContextTokens {
				return nil, sharedproto.ErrCodeContextExceeded
			}
			if offer.Batch > plan.MaxBatchTokens || offer.MaxSteps == 0 || offer.MaxSteps > plan.MaxOutputTokens {
				return nil, sharedproto.ErrCodeCap
			}
			if err := gov.ReportGuards(guards()); err != nil {
				return nil, sharedproto.ErrCodeNotShared
			}
			lease, err := gov.GrantLease(nowFn())
			if err != nil || lease.ID == "" {
				return nil, sharedproto.ErrCodeBusy
			}
			ttlMs := uint64(time.Until(lease.ExpiresAt).Milliseconds())
			if ttlMs == 0 {
				ttlMs = 1
			}
			if ttlMs > 10*60*1000 {
				ttlMs = 10 * 60 * 1000
			}
			return &sharednode.DonorGrant{
				LeaseID: lease.ID, ContextLen: offer.ContextLen,
				Budget:         sharedproto.Budget{WindowMs: 10000, MaxBurstMs: 250},
				DonorCapsClass: "cpu-small", ExpiresMs: ttlMs,
			}, ""
		},
		ExecuteTensors: sharednode.MultiStageExecutorFunc(func(execCtx context.Context, lease string, inputs []sharednode.StageTensor) ([]sharednode.StageTensor, error) {
			spec := plan.specFor(lease, 1)
			decision := gov.Admit(spec.Request, spec.Limits, guards(), nowFn())
			if !decision.Admitted {
				gov.RevokeLease(lease)
				reason := string(decision.Reason)
				if reason == "" {
					reason = "denied"
				}
				if decision.Queued {
					return nil, fmt.Errorf("shared execution queued: %s", reason)
				}
				return nil, fmt.Errorf("shared execution denied: %s", reason)
			}
			if ok, reason := gov.CanStartQuantum(lease, spec.Request.Resource, guards(), nowFn(), spec.Request.FirstQuantum); !ok {
				gov.RevokeLease(lease)
				return nil, fmt.Errorf("shared execution paused: %s", reason)
			}
			runCtx, cancel := context.WithCancel(execCtx)
			defer cancel()
			done := make(chan struct{})
			go func() {
				ticker := time.NewTicker(400 * time.Millisecond)
				defer ticker.Stop()
				for {
					select {
					case <-runCtx.Done():
						return
					case <-done:
						return
					case <-ticker.C:
						if _, err := gov.RenewLease(lease, nowFn()); err != nil {
							cancel()
							return
						}
					}
				}
			}()
			start := nowFn()
			outputs, execErr := plan.StageRunner.ExecuteStageTensors(runCtx, lease, inputs)
			close(done)
			elapsed := nowFn().Sub(start)
			if elapsed > 0 {
				_, _ = gov.Debit(spec.Request.Resource, nowFn(), elapsed)
			}
			gov.RevokeLease(lease)
			if execErr != nil {
				return nil, execErr
			}
			if plan.Cache != nil {
				plan.Cache.onStageComplete(execCtx, plan.ModelID, plan.Stage)
			}
			return outputs, nil
		}),
		OnReceipt: func(sr reciprocity.SignedReceipt) {
			if ledger != nil {
				_, _ = ledger.Apply(sr, nowFn())
			}
			portable.Add(sr)
		},
	})
	return err
}
