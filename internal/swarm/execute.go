package swarm

import (
	"context"
	"fmt"
)

// Execute runs a validated plan with at most concurrency active workers (zero
// means all). It emits results serially as members finish, including a result
// for each member skipped due to cancellation.
func Execute(ctx context.Context, plan Plan, concurrency int, worker Worker, emit func(Result) error) error {
	return execute(ctx, plan, concurrency, NewBoard(), worker, emit)
}

func execute(ctx context.Context, plan Plan, concurrency int, board *Board, worker Worker, emit func(Result) error) error {
	if concurrency < 0 || concurrency > MaxMembers {
		return fmt.Errorf("swarm concurrency must be between 0 and %d", MaxMembers)
	}
	if concurrency == 0 || concurrency > len(plan.Members) {
		concurrency = len(plan.Members)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	env := Env{Board: board, JS: newJSTools(plan.Source)}
	if plan.postingEnabled() {
		board.openInboxes(plan.Members)
	}
	announceStart(env.Board, plan)

	jobs := make(chan Member, len(plan.Members))
	for _, member := range plan.Members {
		jobs <- member
	}
	close(jobs)

	results := make(chan Result)
	for range concurrency {
		go func() {
			for member := range jobs {
				results <- executeMember(ctx, env, plan, member, worker)
			}
		}()
	}

	var emitErr error
	var failed int
	for range plan.Members {
		result := <-results
		if result.Error != "" {
			failed++
		}
		if emitErr == nil {
			if err := emit(result); err != nil {
				emitErr = fmt.Errorf("emit swarm result for %s: %w", result.ID, err)
				cancel()
			}
		}
	}
	if emitErr != nil {
		return emitErr
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("execute swarm: %w", err)
	}
	if failed != 0 {
		return fmt.Errorf("swarm: %d of %d members failed", failed, len(plan.Members))
	}
	return nil
}

func executeMember(ctx context.Context, env Env, plan Plan, member Member, worker Worker) Result {
	var result Result
	if member.Inbox = env.Board.inboxes[member.ID]; member.Inbox != nil {
		defer member.Inbox.close()
	}
	if err := ctx.Err(); err != nil {
		result.Error = err.Error()
	} else {
		result = worker(ctx, member, memberSuffix(member, plan), env.toolsFor(member, plan.Tools))
	}
	result.ID, result.Agent = member.ID, member.Agent
	announceExit(env.Board, result)
	return result
}
