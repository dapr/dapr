/*
Copyright 2026 The Dapr Authors
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at
    http://www.apache.org/licenses/LICENSE-2.0
Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package pending

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_deliverNoWaiter(t *testing.T) {
	t.Parallel()

	p := New()
	assert.False(t, deliver(p, "a/1", []byte("result")))
	assert.False(t, p.Cancel("a/1"))
}

func Test_registerReplacesAndCancelsPrevious(t *testing.T) {
	t.Parallel()

	p := New()
	var first, second *Result
	dereg1 := p.RegisterDispatchCallback("a/1", nil, func(res Result) bool {
		first = &res
		return true
	})
	dereg2 := p.RegisterDispatchCallback("a/1", nil, func(res Result) bool {
		second = &res
		return true
	})
	t.Cleanup(dereg1)
	t.Cleanup(dereg2)

	require.NotNil(t, first)
	assert.True(t, first.Cancelled, "superseded waiter must be cancelled")

	require.True(t, deliver(p, "a/1", []byte("result")))
	require.NotNil(t, second)
	assert.Equal(t, []byte("result"), second.Data)
}

func Test_staleDeregisterDoesNotRemoveNewWaiter(t *testing.T) {
	t.Parallel()

	p := New()
	dereg1 := p.RegisterDispatchCallback("a/1", nil, func(Result) bool { return true })
	dereg2 := p.RegisterDispatchCallback("a/1", nil, func(Result) bool { return true })
	t.Cleanup(dereg2)

	dereg1()
	assert.Equal(t, 1, p.Len(), "stale deregister must not remove the new waiter")
	assert.True(t, deliver(p, "a/1", []byte("result")))
}

func Test_registerCallbackDeliver(t *testing.T) {
	t.Parallel()

	p := New()
	var got *Result
	dereg := p.RegisterDispatchCallback("a/1", nil, func(res Result) bool {
		got = &res
		return true
	})
	t.Cleanup(dereg)

	require.True(t, deliver(p, "a/1", []byte("result")))
	require.NotNil(t, got, "callback must run before Deliver returns")
	assert.Equal(t, []byte("result"), got.Data)
	assert.False(t, got.Cancelled)
	assert.Equal(t, 1, p.Len(), "a callback registration must stay armed across deliveries")

	// The consumer can discard a delivery as stale (completion-token guard)
	// and keep waiting: a later delivery must reach the same callback.
	require.True(t, deliver(p, "a/1", []byte("second")))
	assert.Equal(t, []byte("second"), got.Data)

	dereg()
	assert.Equal(t, 0, p.Len())
	assert.False(t, deliver(p, "a/1", []byte("third")), "a deregistered callback must not fire")
	assert.Equal(t, []byte("second"), got.Data)
}

func Test_registerCallbackCancel(t *testing.T) {
	t.Parallel()

	p := New()
	var got *Result
	dereg := p.RegisterDispatchCallback("a/1", nil, func(res Result) bool {
		got = &res
		return true
	})
	t.Cleanup(dereg)

	require.True(t, p.Cancel("a/1"))
	require.NotNil(t, got)
	assert.True(t, got.Cancelled)
	assert.Equal(t, 1, p.Len(), "cancellation delivers but only deregister removes")
}

func Test_callbackDeliverDeferredCheckedIf(t *testing.T) {
	t.Parallel()

	p := New()
	var got *Result
	dereg := p.RegisterDispatchCallback("a/1", nil, func(res Result) bool {
		got = &res
		return true
	})
	t.Cleanup(dereg)

	run, ok := p.DeliverDeferredCheckedIf("a/1", []byte("result"), nil)
	require.True(t, ok)
	require.NotNil(t, run, "callback waiter delivery must be returned as a thunk")
	assert.Nil(t, got, "callback must not run before the thunk")
	assert.Equal(t, 1, p.Len(), "the registration stays armed for later deliveries")

	assert.True(t, run())
	require.NotNil(t, got)
	assert.Equal(t, []byte("result"), got.Data)
}

func Test_registerCallbackReplacesAndCancelsPrevious(t *testing.T) {
	t.Parallel()

	p := New()
	var got *Result
	_ = p.RegisterDispatchCallback("a/1", nil, func(res Result) bool {
		got = &res
		return true
	})
	var second *Result
	dereg := p.RegisterDispatchCallback("a/1", nil, func(res Result) bool {
		second = &res
		return true
	})
	t.Cleanup(dereg)

	require.NotNil(t, got, "superseded callback waiter must be cancelled on the registering goroutine")
	assert.True(t, got.Cancelled)

	require.True(t, deliver(p, "a/1", []byte("result")))
	require.NotNil(t, second)
	assert.Equal(t, []byte("result"), second.Data)
}

func Test_callbackDeregisterPreventsDelivery(t *testing.T) {
	t.Parallel()

	p := New()
	fired := false
	dereg := p.RegisterDispatchCallback("a/1", nil, func(Result) bool {
		fired = true
		return true
	})
	dereg()

	assert.False(t, deliver(p, "a/1", []byte("result")))
	assert.False(t, fired)
	assert.Equal(t, 0, p.Len())
}

func Test_callbackReentrantRegister(t *testing.T) {
	t.Parallel()

	p := New()
	var inner *Result
	dereg := p.RegisterDispatchCallback("a/1", nil, func(Result) bool {
		// The delivering goroutine re-enters the registry, as a work item
		// continuation dispatching the next turn does.
		p.RegisterDispatchCallback("a/2", nil, func(res Result) bool {
			inner = &res
			return true
		})
		return true
	})
	t.Cleanup(dereg)

	require.True(t, deliver(p, "a/1", []byte("x")))
	require.True(t, deliver(p, "a/2", []byte("y")))
	require.NotNil(t, inner)
	assert.Equal(t, []byte("y"), inner.Data)
}

func Test_concurrent(t *testing.T) {
	t.Parallel()

	p := New()

	var wg sync.WaitGroup
	for i := range 100 {
		wg.Add(2)
		key := string(rune('a'+i%26)) + "/" + string(rune('0'+i%10))
		delivered := make(chan struct{}, 1)
		dereg := p.RegisterDispatchCallback(key, nil, func(Result) bool {
			select {
			case delivered <- struct{}{}:
			default:
			}
			return true
		})
		go func() {
			defer wg.Done()
			deliver(p, key, []byte("x"))
		}()
		go func() {
			defer wg.Done()
			defer dereg()
			<-delivered
		}()
	}
	wg.Wait()
}

func TestDeliverChecked(t *testing.T) {
	p := New()
	found, accepted := p.DeliverChecked("k", []byte("x"))
	assert.False(t, found)
	assert.False(t, accepted)

	take := false
	dereg := p.RegisterDispatchCallback("k", nil, func(Result) bool { return take })
	found, accepted = p.DeliverChecked("k", []byte("x"))
	assert.True(t, found)
	assert.False(t, accepted, "the waiter discarded it")
	take = true
	found, accepted = p.DeliverChecked("k", []byte("x"))
	assert.True(t, found)
	assert.True(t, accepted)
	dereg()

	defer p.RegisterDispatchCallback("u", nil, func(Result) bool { return true })()
	_, accepted = p.DeliverChecked("u", []byte("x"))
	assert.True(t, accepted, "an unchecked waiter takes every delivery")
}

// The cond of DeliverCheckedIf and CancelIf is given the dispatch the waiter
// was registered for, under the registry lock: a registration that starts
// while it runs, as a later dispatch's of the key, waits for the call, which
// goes to the waiter cond was asked about. A cond that says no leaves the
// waiter alone.
func Test_deliverCheckedIf(t *testing.T) {
	for name, tc := range map[string]struct {
		call func(p *Pending, cond func(any) bool) bool
		want Result
	}{
		"deliver": {
			call: func(p *Pending, cond func(any) bool) bool {
				found, _ := p.DeliverCheckedIf("a/1", []byte("result"), cond)
				return found
			},
			want: Result{Data: []byte("result")},
		},
		"cancel": {
			call: func(p *Pending, cond func(any) bool) bool { return p.CancelIf("a/1", cond) },
			want: Result{Cancelled: true},
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := New()
			var lock sync.Mutex
			got := map[string][]Result{}
			record := func(who string) func(Result) bool {
				return func(r Result) bool {
					lock.Lock()
					defer lock.Unlock()
					got[who] = append(got[who], r)
					return true
				}
			}
			t.Cleanup(p.RegisterDispatchCallback("a/1", "earlier", record("earlier")))

			var asked []any
			assert.False(t, tc.call(p, func(d any) bool {
				asked = append(asked, d)
				return false
			}))
			lock.Lock()
			assert.Empty(t, got)
			lock.Unlock()

			starting := make(chan struct{})
			registered := make(chan struct{})
			assert.True(t, tc.call(p, func(d any) bool {
				asked = append(asked, d)
				go func() {
					close(starting)
					t.Cleanup(p.RegisterDispatchCallback("a/1", "later", record("later")))
					close(registered)
				}()
				<-starting
				select {
				case <-registered:
				case <-time.After(100 * time.Millisecond):
				}
				return true
			}))
			<-registered
			assert.Equal(t, []any{"earlier", "earlier"}, asked)
			lock.Lock()
			defer lock.Unlock()
			assert.Empty(t, got["later"], "the later waiter got the call")
			assert.Contains(t, got["earlier"], tc.want)
			assert.Len(t, got["earlier"], 2, "the call, and the cancellation of the earlier waiter as the later one registered")
		})
	}
}

// deliver hands data to the waiter for key, and reports whether there was one.
func deliver(p *Pending, key string, data []byte) bool {
	found, _ := p.DeliverChecked(key, data)
	return found
}
