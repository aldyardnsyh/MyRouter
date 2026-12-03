package gateway

import (
	"context"
	"time"

	"github.com/myrouter/myrouter/internal/provider"
)

// streamPeek is the outcome of awaiting the first usable chunk of a stream.
type streamPeek struct {
	content bool
	err     *provider.Error
}

// awaitFirstContent waits until an upstream stream delivers its first visible
// content or tool-call chunk.
//
// Reasoning models can end their turn inside the reasoning block: upstream
// answers HTTP 200 with an empty message. The client then sees a turn with no
// content at all, which the agent harness reads as "no progress" and retries
// in a loop. Buffering the leading events and waiting for the first real
// chunk lets the caller treat that case as a failed target and fall back to
// the next model in the route chain - before a single byte reached the client.
//
// It returns the (possibly buffered) event channel, whether the stream carried
// an answer, and a transport error when the upstream broke or stalled before
// any answer arrived.
func awaitFirstContent(ctx context.Context, in <-chan provider.StreamEvent, idle time.Duration) (<-chan provider.StreamEvent, bool, *provider.Error) {
	out := make(chan provider.StreamEvent, 16)
	res := make(chan streamPeek, 1)

	go func() {
		defer close(out)
		var buf []provider.StreamEvent
		sawContent := false

		idleT := time.NewTimer(idle)
		defer idleT.Stop()

		// abort drains the upstream without forwarding anything: the caller
		// already gave up on this target.
		abort := func(p streamPeek) {
			res <- p
			for range in {
			}
		}

		for {
			select {
			case <-ctx.Done():
				abort(streamPeek{err: &provider.Error{Category: provider.CatTimeout, Message: "request cancelled"}})
				return
			case <-idleT.C:
				abort(streamPeek{err: &provider.Error{Category: provider.CatTimeout, Message: "upstream stream stalled before content"}})
				return
			case ev, ok := <-in:
				if !ok {
					res <- streamPeek{content: sawContent}
					return
				}
				if !idleT.Stop() {
					select {
					case <-idleT.C:
					default:
					}
				}
				idleT.Reset(idle)

				if ev.Err != nil {
					// The upstream broke mid-stream: forward the error event
					// unchanged (same behavior as before) and stop peeking.
					out <- ev
					res <- streamPeek{content: true}
					return
				}
				if !sawContent {
					buf = append(buf, ev)
					if ev.Delta == "" && len(ev.ToolCalls) == 0 {
						// Reasoning-only chunk: keep buffering.
						continue
					}
					sawContent = true
					for _, b := range buf {
						out <- b
					}
					buf = nil
					continue
				}
				out <- ev
			}
		}
	}()

	p := <-res
	if p.err != nil {
		return nil, false, p.err
	}
	if !p.content {
		return nil, false, nil
	}
	return out, true, nil
}

// isEmptyResponse reports whether an upstream answer carries no usable
// payload: no visible content and no tool calls. A finish reason of
// content_filter is a deliberate refusal, not an empty turn, so it is kept.
func isEmptyResponse(resp *provider.ChatResponse) bool {
	if resp == nil {
		return false
	}
	if len(resp.ToolCalls) > 0 {
		return false
	}
	if resp.Finish == "content_filter" {
		return false
	}
	return len(resp.Content) == 0
}
