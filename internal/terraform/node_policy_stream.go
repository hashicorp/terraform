// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package terraform

import (
	"sync"

	"github.com/hashicorp/terraform/internal/plans"
	"github.com/hashicorp/terraform/internal/tfdiags"
)

// Each producer publishes before its graph vertex returns. Thus a type-close
// event is behind all changes of its type, including dynamically expanded ones.
type policyPlanEvent struct {
	ctx       EvalContext
	change    *plans.ResourceInstanceChange
	closeType string
}

func (inc *policyIncremental) publish(event policyPlanEvent) {
	inc.eventMu.Lock()
	inc.events = append(inc.events, event)
	inc.eventMu.Unlock()
	select {
	case inc.wake <- struct{}{}:
	default:
	}
}

type nodePolicyInputsDone struct{}

func (*nodePolicyInputsDone) Name() string { return "(policy inputs complete)" }
func (*nodePolicyInputsDone) AlwaysRun()   {}
func (*nodePolicyInputsDone) Execute(ctx EvalContext, _ walkOperation) tfdiags.Diagnostics {
	if pg := ctx.PolicyGraph(); pg != nil && pg.incr != nil {
		close(pg.incr.inputsDone)
	}
	return nil
}

type nodePolicyStream struct{}

func (*nodePolicyStream) Name() string { return "(evaluate incremental policies)" }
func (*nodePolicyStream) AlwaysRun()   {}
func (*nodePolicyStream) Execute(ctx EvalContext, _ walkOperation) tfdiags.Diagnostics {
	pg := ctx.PolicyGraph()
	if pg == nil || pg.incr == nil {
		return nil
	}
	inc := pg.incr
	sem := ctx.PolicySemaphore()
	var workers sync.WaitGroup
	for {
		var done bool
		select {
		case <-inc.wake:
		case <-inc.inputsDone:
			done = true
		}
		inc.eventMu.Lock()
		events := inc.events
		inc.events = nil
		inc.eventMu.Unlock()
		for _, e := range events {
			if e.change != nil {
				inc.planned(e.ctx, pg, e.change)
			} else {
				inc.close(e.ctx, pg, e.closeType)
			}
		}
		if done {
			inc.closeAll(ctx, pg)
		}
		inc.mu.Lock()
		ready := inc.takeTouched()
		for _, s := range ready {
			s.working = true
		}
		inc.mu.Unlock()
		for _, s := range ready {
			sem.Acquire()
			workers.Go(func() {
				defer sem.Release()
				for {
					inc.refresh(ctx, s)
					inc.mu.Lock()
					if len(s.pending) == 0 {
						s.working = false
						inc.mu.Unlock()
						return
					}
					inc.mu.Unlock()
				}
			})
		}
		if done {
			workers.Wait()
			return nil
		}
	}
}
