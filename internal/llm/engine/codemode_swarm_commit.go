package engine

import "errors"

// stageSwarm defers native result collection until the async cell succeeds.
// Calls may arrive concurrently, including late returns after cancellation.
func (c *nestedCell) stageSwarm(fn func() error) {
	if fn == nil {
		return
	}
	c.swarmMu.Lock()
	defer c.swarmMu.Unlock()
	if !c.swarmClosed {
		c.swarmCommits = append(c.swarmCommits, fn)
	}
}

// takeSwarmCommits seals the queue whether the cell succeeded or not. The
// caller must invoke any returned callbacks outside the settlement lock.
func (c *nestedCell) takeSwarmCommits(success bool) []func() error {
	c.swarmMu.Lock()
	defer c.swarmMu.Unlock()
	c.swarmClosed = true
	pending := c.swarmCommits
	c.swarmCommits = nil
	if !success {
		return nil
	}
	return pending
}

func runSwarmCommits(pending []func() error) error {
	var failures []error
	for _, fn := range pending {
		if err := runSwarmCommit(fn); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func runSwarmCommit(fn func() error) (err error) {
	// The VM's OnFinish wrapper recovers panics, but that would leave the
	// engine cell nonterminal. Report the uncertain collection instead.
	defer func() {
		if recover() != nil {
			err = errors.New("swarm result collection panicked; outcome unknown")
		}
	}()
	return fn()
}
