package serve

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	providers "github.com/term-llm/term-llm/internal/app/providers"
	"github.com/term-llm/term-llm/internal/app/serve/mentionsearch"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/mentions"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/worktree"
)

func (s *serveServer) trustedMentionBaseDir() (string, error) {
	cwd, err := os.Getwd()
	if s.worktreeRootFn != nil {
		cwd, err = s.worktreeRootFn()
	}
	if err != nil {
		return "", fmt.Errorf("resolve server project root: %w", err)
	}
	return canonicalizeWorktreeBoundary(cwd)
}

func (s *serveServer) resolveMentionSearchRootForProject(ctx context.Context, sessionID, projectID, requestedWorktree string, noProject, firstParty bool) (string, error) {
	if s.projectsEnabled && (firstParty || strings.TrimSpace(projectID) != "") {
		binding, err := s.resolveWorkspace(ctx, serveWorkspaceRequest{
			SessionID: sessionID, ProjectID: projectID, WorktreeDir: requestedWorktree,
			FirstPartyUI: firstParty, FreshConversation: sessionID == "", AllowNoProject: noProject,
		})
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(binding.RuntimeDir) == "" {
			return "", errors.New("choose a project before searching mentions")
		}
		return canonicalizeWorktreeBoundary(binding.RuntimeDir)
	}
	return s.resolveMentionSearchRoot(ctx, sessionID, requestedWorktree)
}

func (s *serveServer) resolveMentionSearchRoot(ctx context.Context, sessionID, requestedWorktree string) (string, error) {
	base, err := s.trustedMentionBaseDir()
	if err != nil {
		return "", err
	}
	gitRoot, gitErr := s.currentGitRoot()
	candidate := ""
	if sessionID != "" && s.store != nil {
		sess, getErr := s.store.Get(ctx, sessionID)
		if getErr == nil && sess != nil {
			candidate = strings.TrimSpace(sess.WorktreeDir)
			if candidate == "" {
				candidate = strings.TrimSpace(sess.CWD)
			}
		} else if getErr != nil && !errors.Is(getErr, session.ErrNotFound) {
			return "", fmt.Errorf("load session: %w", getErr)
		}
	}
	if candidate == "" {
		candidate = strings.TrimSpace(requestedWorktree)
		if candidate != "" {
			if gitErr != nil {
				return "", errors.New("worktree selection requires a Git project")
			}
			wt, wtErr := managedWorktreeForRoot(gitRoot, candidate)
			if wtErr != nil {
				return "", wtErr
			}
			return canonicalizeWorktreeBoundary(wt.Dir)
		}
		if gitErr == nil {
			return canonicalizeWorktreeBoundary(gitRoot)
		}
		return base, nil
	}
	resolved, err := canonicalizeWorktreeBoundary(candidate)
	if err != nil {
		return "", fmt.Errorf("resolve session project root: %w", err)
	}
	if gitErr == nil {
		wt, wtErr := worktree.Get(resolved)
		if wtErr != nil || !sameServePath(wt.RepoRoot, gitRoot) {
			return "", errors.New("session project root does not belong to the served repository")
		}
		return canonicalizeWorktreeBoundary(wt.Dir)
	}
	if !sameServePath(resolved, base) {
		return "", errors.New("session project root does not match the served project")
	}
	return resolved, nil
}

func (s *serveServer) augmentMessagesWithMentions(ctx context.Context, runtime *serveRuntime, sessionID, requestedWorktree string, messages []core.Message) {
	if !mentions.EnabledFromEnv() || runtime == nil {
		return
	}
	root := ""
	if runtime.toolMgr != nil {
		root = strings.TrimSpace(runtime.toolMgr.BaseDir())
	}
	if root == "" {
		resolved, err := s.resolveMentionSearchRoot(ctx, sessionID, requestedWorktree)
		if err != nil {
			return
		}
		root = resolved
	}
	if root == "" {
		return
	}
	mentionsearch.AugmentMessages(ctx, root, messages)
}

func (s *serveServer) MentionConfig() *config.Config { return s.currentConfig() }

func (s *serveServer) MentionProviders() []providers.Info { return s.offeredProviders() }
func (s *serveServer) MentionSearchRoot(ctx context.Context, sessionID, projectID, worktree string, noProject, firstParty bool) (string, error) {
	return s.resolveMentionSearchRootForProject(ctx, sessionID, projectID, worktree, noProject, firstParty)
}

var _ mentionsearch.Host = (*serveServer)(nil)
