package sessions

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
)

// retireBackends detaches encoder and source work without treating Stop's
// return as proof that either finished. A nil error from this function only
// means retirement was accepted; settleRetirement runs after the outcomes.
func (b *Broker) retireBackends(ctx context.Context, s *brokerSession, stopSource bool) error {
	return b.retireSessionBackends(ctx, s, stopSource, true)
}

func (b *Broker) retireSessionBackends(ctx context.Context, s *brokerSession, stopSource, retireEncoder bool) error {
	if s == nil {
		return nil
	}
	var src core.SourceRetirement
	var pendingSource core.SourceRetirement
	var enc core.EncoderRetirement
	var failed error
	if remote, ok := b.deps.DistributedHLS.(interface {
		EncoderRetirement(string) (core.EncoderRetirement, bool)
	}); retireEncoder && ok && ownsDistributed(b.deps.DistributedHLS, s.public.ID) {
		if token, owned := remote.EncoderRetirement(s.public.ID); owned {
			enc = token
		}
	}
	if retireEncoder && b.deps.Transcoder != nil {
		sess, ok := b.transcodeSession(s.public.ID)
		if ok && sess != nil {
			if owned, isOwned := sess.(core.OwnedEncoderSession); isOwned {
				if enc == nil {
					enc = owned.EncoderRetirement()
				}
				if err := owned.RetireEncoder(); err != nil && !errors.Is(err, core.ErrEncoderPending) {
					failed = err
					// Retain an already captured remote token on uncertain stop.
				}
			}
		}
		// Stop still removes the session before Stop returns. RetireEncoder
		// only seals the outcome the barrier waits on.
		b.transcodeStop(s.public.ID)
	}
	if stopSource {
		if owned, isOwned := b.deps.Playback.(core.OwnedSourcePlayback); isOwned {
			outcome, ok := owned.SourceRetirement(s.playID)
			if !ok {
				b.deps.Playback.Stop(s.playID)
			} else if err := retirePlaybackSource(ctx, owned, s.playID, outcome); err != nil {
				if enc != nil && errors.Is(err, core.ErrNotAvailable) {
					// An encoder still shutting down (for example an in-flight or
					// async local recovery session) can briefly hold an
					// EncoderInputLease on s.playID. Retry RetireSource once
					// enc.EncoderDone() proves the encoder and its lease drained.
					pendingSource = outcome
				} else if failed == nil {
					failed = err
				}
			} else {
				src = outcome
			}
		} else {
			b.deps.Playback.Stop(s.playID)
		}
	}
	if src == nil && pendingSource == nil && enc == nil {
		b.settleRetirement(context.WithoutCancel(ctx), s, failed == nil)
		return failed
	}
	go b.awaitRetirement(context.WithoutCancel(ctx), s, src, pendingSource, enc, failed != nil)
	return failed
}

func (b *Broker) awaitRetirement(ctx context.Context, s *brokerSession, src, pendingSource core.SourceRetirement, enc core.EncoderRetirement, failed bool) {
	if src != nil && src.Done() != nil {
		select {
		case <-src.Done():
			if err := src.Err(); err != nil {
				failed = true
				if b.deps.OnEventError != nil {
					b.deps.OnEventError(err)
				}
			}
		case <-ctx.Done():
			failed = true
		}
	}
	if enc != nil && enc.EncoderDone() != nil {
		select {
		case <-enc.EncoderDone():
			if err := enc.EncoderErr(); err != nil {
				failed = true
				if err == core.ErrEncoderInputUnverified {
					// Legacy and remote producers may lack an input receipt.
					// Keep the transfer barrier until verified settlement.
					if b.deps.Logger != nil {
						b.deps.Logger.Debug("encoder retirement incomplete", "session", s.public.ID, "err", err)
					}
				} else if b.deps.OnEventError != nil {
					b.deps.OnEventError(err)
				}
			}
		case <-ctx.Done():
			failed = true
		}
	}
	if pendingSource != nil {
		if owned, isOwned := b.deps.Playback.(core.OwnedSourcePlayback); isOwned {
			if err := retirePlaybackSource(ctx, owned, s.playID, pendingSource); err != nil {
				failed = true
				if b.deps.OnEventError != nil {
					b.deps.OnEventError(err)
				}
			} else if pendingSource.Done() != nil {
				select {
				case <-pendingSource.Done():
					if err := pendingSource.Err(); err != nil {
						failed = true
						if b.deps.OnEventError != nil {
							b.deps.OnEventError(err)
						}
					}
				case <-ctx.Done():
					failed = true
				}
			}
		} else if b.deps.Playback != nil {
			b.deps.Playback.Stop(s.playID)
		}
	}
	// Encoder input that is still unverified stays pending until EncoderDone.
	// A closed Done with ErrEncoderInputUnverified is not a successful drain.
	b.settleRetirement(ctx, s, !failed)
}

func retirePlaybackSource(ctx context.Context, owned core.OwnedSourcePlayback, id string, outcome core.SourceRetirement) error {
	if source, ok := owned.(interface {
		RetireSourceContext(context.Context, string, core.SourceRetirement) error
	}); ok {
		return source.RetireSourceContext(ctx, id, outcome)
	}
	return owned.RetireSource(id, outcome)
}
