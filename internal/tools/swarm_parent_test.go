package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestSwarmParentReadsAndPostsDuringRun(t *testing.T) {
	ctx := core.ContextWithSessionID(t.Context(), "swarm-parent-board")
	started, release := make(chan struct{}), make(chan struct{})
	spawn := swarmTestTool(&swarmTestRunner{run: func(ctx context.Context, _, _ string, _ int, _ string, _ SubagentEventCallback, opts SpawnAgentRunOptions) (SpawnAgentRunResult, error) {
		if _, err := invokeSwarmTestBoard(ctx, opts.Swarm.HostTools, "board_post", `{"message":"found a bug"}`); err != nil {
			return SpawnAgentRunResult{}, err
		}
		close(started)
		<-release
		page, err := invokeSwarmTestBoard(ctx, opts.Swarm.HostTools, "board_read", `{}`)
		return SpawnAgentRunResult{Output: page, SessionID: opts.ChildSessionID}, err
	}}, 1)
	receipt := make(chan core.ToolOutput, 1)
	go func() {
		out, err := spawn.RunSwarm(ctx, json.RawMessage(oneSwarmMember), func(func() error) {})
		if err != nil {
			t.Error(err)
		}
		receipt <- out
	}()
	<-started

	var boards []struct{ ID, Status string }
	raw, err := spawn.CallSwarmBoard(ctx, "list", json.RawMessage(`{}`))
	must.NoErr(t, err)
	must.NoErr(t, json.Unmarshal(raw, &boards))
	if len(boards) != 1 || boards[0].Status != "running" {
		t.Fatalf("list = %s", raw)
	}
	id := boards[0].ID
	read, post := json.RawMessage(`{"id":"`+id+`"}`), json.RawMessage(`{"id":"`+id+`","to":["w01"],"message":"also check the lexer"}`)

	// An exhausted wake turn may look but not steer or launch.
	restricted := ContextWithAgentLifecycleRestricted(ctx)
	if spawn.SwarmLimit(restricted) != 0 || spawn.SwarmBoardLimit() != 1 {
		t.Fatal("restricted turn limits are wrong")
	}
	if raw, err = spawn.CallSwarmBoard(restricted, "read", read); err != nil || !strings.Contains(string(raw), "found a bug") {
		t.Fatalf("restricted read = %s, %v", raw, err)
	}
	if _, err = spawn.CallSwarmBoard(restricted, "post", post); err == nil {
		t.Fatal("restricted turn posted")
	}
	if _, err = spawn.CallSwarmBoard(core.ContextWithSessionID(t.Context(), "someone-else"), "read", read); err == nil {
		t.Fatal("another session read the board")
	}

	_, err = spawn.CallSwarmBoard(ctx, "post", post)
	must.NoErr(t, err)
	close(release)
	var result struct {
		ID         string `json:"id"`
		BoardPosts int    `json:"board_posts"`
		Members    []struct{ Output string }
	}
	must.NoErr(t, json.Unmarshal((<-receipt).Programmatic, &result))
	if result.ID != id || result.BoardPosts != 1 || !strings.Contains(result.Members[0].Output, "also check the lexer") {
		t.Fatalf("receipt = %+v, want ID %s and one worker post", result, id)
	}
}
