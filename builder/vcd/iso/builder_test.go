package iso

import (
	"context"
	"testing"

	"github.com/hashicorp/packer-plugin-sdk/multistep"
)

type ctxStep struct{ ctx context.Context }

func (s *ctxStep) Run(ctx context.Context, _ multistep.StateBag) multistep.StepAction {
	s.ctx = ctx
	return multistep.ActionHalt
}

func (s *ctxStep) Cleanup(multistep.StateBag) {}

// With -on-error=abort Packer skips the cleanup that ends the periodic console
// pictures, so the end of the build itself has to stop them.
func TestRunStepsEndsBackgroundWork(t *testing.T) {
	step := &ctxStep{}
	runSteps(context.Background(), &multistep.BasicRunner{Steps: []multistep.Step{step}}, new(multistep.BasicStateBag))
	if step.ctx.Err() == nil {
		t.Fatal("the steps' context is still active after the build")
	}
}
