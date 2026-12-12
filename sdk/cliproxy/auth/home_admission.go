package auth

import (
	"context"
	"errors"
	"os"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// waitHomeAdmission extends only the first Home selection, before any provider
// attempt. A slot holds no credential or lease. Short waits use normal retries.
func (m *Manager) waitHomeAdmission(ctx context.Context, session *continuitySession, model string, opts cliproxyexecutor.Options, err error, attempt, limit int, maxWait time.Duration) (bool, error) {
	if !m.HomeEnabled() || model == "" || model != os.Getenv("HOME_ADMISSION_QUEUE_MODEL") ||
		session.terminated || session.budgetExhausted || !session.deadline.IsZero() ||
		pinnedAuthIDFromMetadata(opts.Metadata) != "" || cliproxyexecutor.RequiredUpstreamWebsocket(ctx) {
		return false, nil
	}
	var cooldown *homeDispatchRetryAfterError
	if !errors.As(err, &cooldown) || cooldown == nil || isHomeRetryRoundExhausted(err) {
		return false, nil
	}
	if session.homeAdmissionWaited {
		return false, err
	}
	observeHomeCooldownRetryLimit(cooldown, &limit, true)
	const ceiling = time.Minute
	if attempt != 0 || maxWait <= 0 || cooldown.retryAfter <= maxWait || cooldown.retryAfter > ceiling || !m.homeRetryAllowed(attempt, limit) {
		return false, nil
	}
	wait := jitteredCooldownWait(cooldown.retryAfter, ceiling)
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= wait {
		return false, err
	}
	select {
	case m.homeAdmissionSlots <- struct{}{}:
		defer func() { <-m.homeAdmissionSlots }()
	default:
		return false, err
	}
	session.homeAdmissionWaited = true
	logEntryWithRequestID(ctx).Infof("Home admission queued model=%s wait_ms=%d slots_used=%d", model, wait.Milliseconds(), len(m.homeAdmissionSlots))
	if errWait := m.getContinuityClock().Wait(ctx, wait); errWait != nil {
		return false, errWait
	}
	if errCtx := ctx.Err(); errCtx != nil {
		return false, errCtx
	}
	return true, nil
}
