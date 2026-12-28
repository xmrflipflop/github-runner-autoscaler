package controller

import (
	"context"
	"time"
)

// reconcileFromDocker lists one scale set's containers and reconciles them
// (the per-scale-set entry point used by unit tests; production reconciles
// every scale set against one shared inventory in Manager.tick).
func reconcileFromDocker(c *Controller, ctx context.Context) error {
	list, err := c.provision.ListManaged(ctx)
	if err != nil {
		c.setDockerOK(false)
		return err
	}
	c.setDockerOK(true)
	return c.reconcileDocker(ctx, list)
}

// recoverFromDocker lists one scale set's containers and runs its restart
// reconciliation (production: Manager.recover with a shared inventory).
func recoverFromDocker(c *Controller, ctx context.Context) error {
	list, err := c.provision.ListManaged(ctx)
	if err != nil {
		c.setDockerOK(false)
		return err
	}
	c.setDockerOK(true)
	return c.recover(ctx, list)
}

// nowMinus returns the current time minus d.
func nowMinus(d time.Duration) time.Time { return time.Now().Add(-d) }

// Shared fixture names.
const (
	cidBusy    = "cid-busy"
	cidDead    = "cid-dead"
	cidOld     = "cid-old"
	runnerGone = "runner-gone"
	runnerX    = "runner-x"
	cidBad     = "cid-bad"
)
