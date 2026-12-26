package resolver

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/nzb"
)

type attemptOutcome uint8

const (
	attemptReady attemptOutcome = iota
	attemptDeferred
	attemptFailed
	attemptInterrupted
)

type attemptReason uint8

const (
	attemptSucceeded attemptReason = iota
	attemptCanceled
	attemptTimedOut
	attemptValidationLimit
	attemptQuotaRefused
	attemptPreparing
	attemptGrabRefused
	attemptInvalidNZB
	attemptLayoutUnknown
	attemptWrongContent
	attemptNoUsableFile
	attemptMissingArticle
	attemptCorruptArticle
	attemptRejected
	attemptUnhealthy
	attemptOtherFailure
)

type attemptScope uint8

const (
	attemptOnly attemptScope = iota
	attemptResolve
	attemptAccount
	attemptRelease
	attemptTarget
)

type attemptRetry uint8

const (
	retryNotNeeded attemptRetry = iota
	retryByCaller
	retryAfterRefusal
	retryOtherSource
	retryWithNewAllowance
)

type attemptCleanup uint8

const (
	attemptCleanupComplete attemptCleanup = iota
	attemptCleanupBackgroundOwned
)

// sourceAttemptResult describes one candidate. The validation record carries
// the original error, timing and remaining evidence for existing callers.
// Search coverage belongs to the resolve and can be incomplete even when this
// candidate succeeds. A retry disposition records what this attempt permits.
// The resolver still decides when to try again. The caller owns its context
// and any check join; cleanup describes work remaining after the attempt.
type sourceAttemptResult struct {
	validation
	outcome          attemptOutcome
	reason           attemptReason
	scope            attemptScope
	retry            attemptRetry
	retryAt          time.Time
	searchIncomplete bool
	cleanup          attemptCleanup
}

// describeCandidateCheck reports a negative health answer even when the
// checker returned no error. A grab alone has no health verdict yet.
func describeCandidateCheck(ctx context.Context, v validation) sourceAttemptResult {
	result := describeSourceAttempt(ctx, v)
	if v.err == nil && !v.healthy {
		result.outcome, result.reason, result.scope, result.retry = attemptFailed, attemptUnhealthy, attemptTarget, retryOtherSource
	}
	return result
}

func describeSourceAttempt(ctx context.Context, v validation) sourceAttemptResult {
	result := sourceAttemptResult{
		validation:       v,
		searchIncomplete: core.SearchCoverageFrom(ctx).Incomplete(),
	}
	if v.stagedHealth != nil {
		// The background check finishes under the service's context.
		result.cleanup = attemptCleanupBackgroundOwned
	}
	if v.err == nil {
		return result
	}

	var refusal *newznab.GrabRefusal
	var apiErr *newznab.APIError
	result.outcome, result.retry = attemptFailed, retryByCaller
	err := v.err
	switch {
	case errors.Is(err, errHealthBudget):
		result.outcome, result.reason, result.scope, result.retry = attemptDeferred, attemptValidationLimit, attemptResolve, retryWithNewAllowance
	case errors.As(err, &apiErr) && apiErr.Budget:
		result.outcome, result.reason, result.scope, result.retry = attemptDeferred, attemptQuotaRefused, attemptAccount, retryAfterRefusal
	case errors.Is(err, core.ErrBudgetExhausted):
		// The shared sentinel also covers local and speculative allowances.
		result.outcome, result.reason, result.retry = attemptDeferred, attemptQuotaRefused, retryWithNewAllowance
	case errors.As(err, &refusal):
		result.outcome, result.reason, result.scope, result.retry = attemptDeferred, attemptGrabRefused, attemptRelease, retryAfterRefusal
		result.retryAt = refusal.RetryAt
	case errors.Is(err, core.ErrForegroundOnly):
		result.outcome, result.reason, result.retry = attemptDeferred, attemptPreparing, retryWithNewAllowance
	case errors.Is(err, core.ErrPreparing):
		result.outcome, result.reason = attemptDeferred, attemptPreparing
	case errors.Is(err, core.ErrSourceLayoutUnknown):
		result.outcome, result.reason = attemptInterrupted, attemptLayoutUnknown
	case errors.Is(err, core.ErrWrongContent):
		result.reason, result.scope, result.retry = attemptWrongContent, attemptTarget, retryOtherSource
	case errors.Is(err, core.ErrArticleMissing):
		result.reason, result.scope, result.retry = attemptMissingArticle, attemptTarget, retryOtherSource
	case errors.Is(err, core.ErrArticleCorrupt):
		result.reason, result.scope, result.retry = attemptCorruptArticle, attemptTarget, retryOtherSource
	case errors.Is(err, nzb.ErrInvalid), strings.Contains(err.Error(), "is not an NZB"):
		result.reason, result.scope, result.retry = attemptInvalidNZB, attemptRelease, retryOtherSource
	case errors.Is(err, core.ErrNoUsableFile):
		result.reason, result.scope, result.retry = attemptNoUsableFile, attemptTarget, retryOtherSource
	case errors.Is(err, core.ErrReleaseRejected), errors.Is(err, core.ErrReleaseIdentity):
		// This error can describe a title-specific rejection. Leave the
		// durable scope to the existing evidence and failed-grab rules.
		result.reason, result.scope, result.retry = attemptRejected, attemptTarget, retryOtherSource
	case errors.Is(err, context.Canceled):
		result.outcome, result.reason = attemptInterrupted, attemptCanceled
	case errors.Is(err, context.DeadlineExceeded), checkTimedOut(err):
		result.outcome, result.reason = attemptInterrupted, attemptTimedOut
	default:
		result.reason = attemptOtherFailure
	}
	if result.retryAt.IsZero() {
		result.retryAt = core.SourceRetryAt(err)
	}
	return result
}

// permanentGrab retains the existing failed-grab and error propagation rules,
// including errors that also wrap a more specific refusal.
func (a sourceAttemptResult) permanentGrab() bool {
	return permanentGrabFailure(a.err)
}

// refundHealthSlot follows the existing admission rule even if a joined error
// also carries another failure. The attempt did not reach the health check.
func (a sourceAttemptResult) refundHealthSlot() bool {
	return !a.healthChecked && (errors.Is(a.err, core.ErrBudgetExhausted) || errors.Is(a.err, core.ErrReleaseIdentity))
}
