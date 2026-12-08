package dispatcher_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dj-oyu/mcp-gateway/internal/dispatcher"
	"github.com/dj-oyu/mcp-gateway/internal/mcpclient"
)

type fakeCaller struct {
	fn func(ctx context.Context, serverURL, toolName string, args map[string]any) (mcpclient.ToolCallResult, error)
}

func (f *fakeCaller) CallTool(ctx context.Context, serverURL, toolName string, args map[string]any) (mcpclient.ToolCallResult, error) {
	return f.fn(ctx, serverURL, toolName, args)
}

func TestDispatcher_KeyedMutexSerializesSameWorkspaceAndParallelizesDifferentKeys(t *testing.T) {
	var inSameWS atomic.Int32
	var maxSameWS atomic.Int32
	var inDiffKeys atomic.Int32
	diffParallelCh := make(chan struct{}, 2)

	caller := &fakeCaller{
		fn: func(ctx context.Context, serverURL, toolName string, args map[string]any) (mcpclient.ToolCallResult, error) {
			if toolName == "same_ws" {
				cur := inSameWS.Add(1)
				for {
					prev := maxSameWS.Load()
					if cur <= prev || maxSameWS.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(30 * time.Millisecond)
				inSameWS.Add(-1)
				return mcpclient.ToolCallResult{Text: "ok"}, nil
			}
			// Different keys should run concurrently
			inDiffKeys.Add(1)
			diffParallelCh <- struct{}{}
			// Wait briefly for the second goroutine to enter simultaneously
			deadline := time.After(200 * time.Millisecond)
			for inDiffKeys.Load() < 2 {
				select {
				case <-deadline:
					inDiffKeys.Add(-1)
					return mcpclient.ToolCallResult{Text: "not-parallel", IsError: true}, nil
				default:
					time.Sleep(2 * time.Millisecond)
				}
			}
			time.Sleep(20 * time.Millisecond)
			inDiffKeys.Add(-1)
			return mcpclient.ToolCallResult{Text: "parallel"}, nil
		},
	}

	disp := dispatcher.New(caller, time.Hour)

	// 1. Same (server, workspace) must be serialized (Quint INV: mutexExcludesConcurrentWrites)
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := disp.RunSync(context.Background(), dispatcher.CallRequest{
				Server:    "pi-sandbox",
				ServerURL: "http://pi",
				ToolName:  "same_ws",
				Workspace: "ws-a",
			})
			if err != nil {
				t.Errorf("RunSync same_ws: %v", err)
			}
		}()
	}
	wg.Wait()
	if maxSameWS.Load() != 1 {
		t.Fatalf("expected max concurrent writes on same workspace = 1, got %d", maxSameWS.Load())
	}

	// 2. Different workspaces run in parallel
	results := make(chan mcpclient.ToolCallResult, 2)
	for _, ws := range []string{"ws-a", "ws-b"} {
		wg.Add(1)
		go func(workspace string) {
			defer wg.Done()
			res, err := disp.RunSync(context.Background(), dispatcher.CallRequest{
				Server:    "pi-sandbox",
				ServerURL: "http://pi",
				ToolName:  "diff_ws",
				Workspace: workspace,
			})
			if err != nil {
				t.Errorf("RunSync diff_ws: %v", err)
			}
			results <- res
		}(ws)
	}
	wg.Wait()
	close(results)
	for r := range results {
		if r.IsError || r.Text != "parallel" {
			t.Fatalf("expected parallel execution for different workspaces, got %+v", r)
		}
	}
}

func TestDispatcher_AsyncJobWaitAndIdempotentKill(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})

	caller := &fakeCaller{
		fn: func(ctx context.Context, _ string, toolName string, _ map[string]any) (mcpclient.ToolCallResult, error) {
			if toolName == "build" {
				started <- struct{}{}
				select {
				case <-release:
					return mcpclient.ToolCallResult{Text: "build succeeded"}, nil
				case <-ctx.Done():
					return mcpclient.ToolCallResult{}, ctx.Err()
				}
			}
			return mcpclient.ToolCallResult{Text: "done"}, nil
		},
	}

	disp := dispatcher.New(caller, time.Hour)

	// 1. Submit async job & wait with short timeout -> still Running
	job1 := disp.SubmitAsync("sess-1", dispatcher.CallRequest{
		Server:    "esp-broker",
		ServerURL: "http://esp",
		ToolName:  "build",
		Workspace: "proj-1",
	})
	<-started

	snap, done, err := disp.Wait(context.Background(), job1.ID, 20*time.Millisecond)
	if err != nil || done || snap.Status != dispatcher.JobRunning {
		t.Fatalf("expected still Running after short wait, got snap=%+v done=%v err=%v", snap, done, err)
	}

	// 2. Release backend -> Long Polling wait wakes up with Completed
	go func() {
		time.Sleep(15 * time.Millisecond)
		close(release)
	}()
	snap, done, err = disp.Wait(context.Background(), job1.ID, time.Second)
	if err != nil || !done || snap.Status != dispatcher.JobCompleted || snap.Output != "build succeeded" {
		t.Fatalf("expected Completed, got snap=%+v done=%v err=%v", snap, done, err)
	}

	// 3. Kill on already Completed job is idempotent no-op (Quint INV: terminalJobImmutable)
	afterKill, err := disp.Kill(job1.ID)
	if err != nil || afterKill.Status != dispatcher.JobCompleted {
		t.Fatalf("terminal job must remain Completed after Kill, got %+v err=%v", afterKill, err)
	}

	// 4. Submit another long job and kill it while Running -> Cancelled and wakes waiter!
	release = make(chan struct{}) // fresh unclosed channel
	job2 := disp.SubmitAsync("sess-2", dispatcher.CallRequest{
		Server:    "esp-broker",
		ServerURL: "http://esp",
		ToolName:  "build",
		Workspace: "proj-1",
	})
	<-started

	waitDone := make(chan dispatcher.JobSnapshot, 1)
	go func() {
		s, _, _ := disp.Wait(context.Background(), job2.ID, 2*time.Second)
		waitDone <- s
	}()
	time.Sleep(15 * time.Millisecond)

	killed, err := disp.Kill(job2.ID)
	if err != nil || killed.Status != dispatcher.JobCancelled {
		t.Fatalf("expected Cancelled from Kill, got %+v err=%v", killed, err)
	}

	select {
	case woken := <-waitDone:
		if woken.Status != dispatcher.JobCancelled {
			t.Fatalf("waiter should wake with Cancelled, got %+v", woken)
		}
	case <-time.After(time.Second):
		t.Fatal("waiter was not woken after Kill")
	}
}
