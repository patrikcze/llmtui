//go:build llmtui_mlx_shim

// This file is not part of the llmtui-mlx-worker module's own packages. The
// worker build (workers/mlx/build.sh) copies it into a throwaway vendored
// copy of the pinned upstream package github.com/ollama/ollama/mlxrunner; the
// upstream files themselves stay byte-for-byte what go.sum verifies. The build
// tag keeps it out of every build that does not go through that script.
//
// Upstream exposes generation only through Execute, which serves
// unauthenticated HTTP on 127.0.0.1. This shim mirrors Execute and its
// /v1/completions handler (server.go at the pinned tag) without the HTTP server, so
// the worker can serve llmtui over its own stdin/stdout pipes instead.

package mlxrunner

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ollama/ollama/envconfig"
	"github.com/ollama/ollama/mlx"
	"github.com/ollama/ollama/mlx/mlxthread"
	"github.com/ollama/ollama/mlxrunner/sample"
)

// LLMTUISession is one loaded model with its scheduler running.
type LLMTUISession struct {
	runner *Runner
	thread *mlxthread.Thread
	cancel context.CancelFunc
	stop   chan struct{}
	done   chan error
}

// LLMTUIMemory is the MLX allocator state in bytes.
type LLMTUIMemory struct {
	Active int `json:"active"`
	Peak   int `json:"peak"`
	Cache  int `json:"cache"`
}

// LLMTUIOpen initializes MLX on its owning thread, loads modelName from the
// manifest store named by OLLAMA_MODELS and starts the request scheduler.
func LLMTUIOpen(ctx context.Context, modelName string, contextHint int) (*LLMTUISession, error) {
	thread, err := mlxthread.Start("llmtui-mlx", func() error {
		if err := mlx.CheckInit(); err != nil {
			return fmt.Errorf("MLX not available: %w", err)
		}
		if !mlx.GPUIsAvailable() {
			return errors.New("MLX reports no GPU device")
		}
		if mlx.CUDAIsAvailable() {
			return errors.New("MLX CUDA devices are not supported by llmtui")
		}
		mlx.SetDefaultDeviceGPU()
		return nil
	})
	if err != nil {
		return nil, err
	}
	s := &LLMTUISession{
		runner: &Runner{
			parallelContext: contextHint,
			parallel:        int(envconfig.NumParallel()),
			Requests:        make(chan queuedRequest),
			mlxThread:       thread,
		},
		thread: thread,
		done:   make(chan error, 1),
	}
	if err := thread.Do(ctx, func() error { return s.runner.Load(modelName) }); err != nil {
		_ = thread.Stop(context.Background(), clearMLX)
		return nil, err
	}
	runCtx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.stop = make(chan struct{})
	go func() { s.done <- s.runner.runBatchRequests(runCtx, s.stop) }()
	return s, nil
}

// ContextLength is the model's maximum context in tokens.
func (s *LLMTUISession) ContextLength() int { return s.runner.contextLength }

// CountTokens returns the exact prompt token count the runner would use.
func (s *LLMTUISession) CountTokens(prompt string) int {
	return len(s.runner.Tokenizer.Encode(prompt, s.runner.Tokenizer.AddBOS()))
}

// Memory reads the MLX allocator counters on the owning thread.
func (s *LLMTUISession) Memory(ctx context.Context) (LLMTUIMemory, error) {
	return mlxthread.Call(ctx, s.thread, func() (LLMTUIMemory, error) {
		return LLMTUIMemory{Active: mlx.ActiveMemory(), Peak: mlx.PeakMemory(), Cache: mlx.CacheMemory()}, nil
	})
}

// Complete runs one completion of an already rendered prompt, calling fn for
// every streamed response including the final one. Cancelling ctx stops the
// request; Complete then waits for the scheduler to release it, so the
// session is reusable as soon as Complete returns.
func (s *LLMTUISession) Complete(ctx context.Context, req CompletionRequest, fn func(CompletionResponse)) error {
	if s.runner.Sampler == nil {
		return errors.New("this model does not support text generation")
	}
	request := request{CompletionRequest: req, Responses: make(chan CompletionResponse, 8)}
	request.SamplerOpts = sample.Options{
		Temperature:      req.Options.Temperature,
		TopP:             req.Options.TopP,
		MinP:             req.Options.MinP,
		TopK:             req.Options.TopK,
		RepeatLastN:      req.Options.RepeatLastN,
		RepeatPenalty:    req.Options.RepeatPenalty,
		PresencePenalty:  req.Options.PresencePenalty,
		FrequencyPenalty: req.Options.FrequencyPenalty,
		Seed:             req.Options.Seed,
		UseSeed:          req.Options.Seed >= 0,
	}
	if err := s.runner.Prepare(&request); err != nil {
		return err
	}
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	request.Ctx = reqCtx

	select {
	case <-ctx.Done():
		request.Grammar.close()
		return ctx.Err()
	case s.runner.Requests <- request:
	}

	for {
		select {
		case response, ok := <-request.Responses:
			if !ok {
				return ctx.Err()
			}
			if response.Error != nil {
				return response.Error
			}
			fn(response)
		case <-ctx.Done():
			// The scheduler observes request.Ctx and closes Responses once the
			// sequence is retired. Drain so the next request finds it idle.
			drain := time.NewTimer(30 * time.Second)
			defer drain.Stop()
			for {
				select {
				case _, ok := <-request.Responses:
					if !ok {
						return ctx.Err()
					}
				case <-drain.C:
					return fmt.Errorf("MLX request did not stop after cancellation: %w", ctx.Err())
				}
			}
		}
	}
}

// clearMLX releases MLX streams and cached buffers; it must run on the
// owning thread before that thread exits (as Ollama's runner does).
func clearMLX() {
	mlx.ClearStreams()
	mlx.ClearCache()
}

// Close stops the scheduler at a round boundary, releases the model on the
// MLX thread and stops that thread.
func (s *LLMTUISession) Close(ctx context.Context) error {
	close(s.stop)
	var err error
	select {
	case err = <-s.done:
	case <-ctx.Done():
		s.cancel()
		err = <-s.done
	}
	s.cancel()
	_ = s.thread.Do(ctx, func() error { s.runner.Close(); return nil })
	if stopErr := s.thread.Stop(ctx, clearMLX); stopErr != nil && err == nil {
		err = stopErr
	}
	if errors.Is(err, context.Canceled) {
		err = nil
	}
	return err
}
