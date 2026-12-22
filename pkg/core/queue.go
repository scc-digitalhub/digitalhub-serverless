// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"time"
)

type queueDeadlineKey struct{}

// WithQueueDeadline returns a context that tells the workload until when a
// call may wait for capacity. The pipeline sets it from the queue timeout, so
// that the time waited for admission and the time waited for a free worker
// have one bound. A workload that cannot start the call by then returns
// ErrBusy, or ErrUpstream when nothing of it is able to take calls at all.
func WithQueueDeadline(ctx context.Context, deadline time.Time) context.Context {
	return context.WithValue(ctx, queueDeadlineKey{}, deadline)
}

// QueueDeadline returns the deadline set by WithQueueDeadline.
func QueueDeadline(ctx context.Context) (deadline time.Time, ok bool) {
	deadline, ok = ctx.Value(queueDeadlineKey{}).(time.Time)
	return deadline, ok
}
