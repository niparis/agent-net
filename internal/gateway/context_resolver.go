package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	dbsessions "github.com/niparis/agent-net/internal/db/sessions"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

type resolvedContext struct {
	Project       string
	Repo          string
	Agent         string
	RepoCharter   protocol.Charter
	AgentCharter  protocol.Charter
	CallerContext bool
	Graph         protocol.Graph
	Settings      settings.Snapshot
}

func (c resolvedContext) resolveSetting(key string, session, run map[string]json.RawMessage) (settings.Effective, error) {
	return c.Settings.Resolve(key, settings.Where{Repo: c.Repo, Agent: c.Agent, Session: session, Run: run})
}

// resolveRepoContext retains the project-keyed delivery compatibility path.
func (s *Store) resolveRepoContext(project string) (resolvedContext, error) {
	return s.resolveRepoContextCtx(context.Background(), project)
}

// resolveRepoContextCtx is resolveRepoContext inside a read that ctx records.
func (s *Store) resolveRepoContextCtx(ctx context.Context, project string) (resolvedContext, error) {
	var c resolvedContext
	var err error
	c.Graph, err = s.graphCtx(ctx)
	if err != nil {
		return c, err
	}
	c.Settings, err = s.settingsSnapshotCtx(ctx)
	if err != nil {
		return c, err
	}
	c.Repo = chartedProject(c.Graph, project)
	for _, node := range c.Graph.Nodes {
		if node.Name == c.Repo {
			c.RepoCharter = node.Charter
			break
		}
	}
	return c, nil
}

// resolveSessionContext resolves a lasting session or worker using its caller.
func (s *Store) resolveSessionContext(session string) (resolvedContext, error) {
	if pending, err := s.SessionAgentPending(session); err != nil {
		return resolvedContext{}, err
	} else if pending {
		return resolvedContext{}, reject("session Agent selection is pending")
	}
	return s.resolveContext(session, "", false)
}

// sessionIdentity is the durable identity and repo context. Project is the
// legacy adapter for sessions reported by old daemons without repo metadata.
func sessionIdentityQuery(q interface{ QueryRow(string, ...any) *sql.Row }, session string) (project, agent, harness string, worker bool, err error) {
	row, err := dbsessions.On(q).SessionIdentity(stmtCtx, session)
	return row.Project, row.AgentID, row.Harness, row.Worker != "", err
}

func (s *Store) sessionIdentity(session string) (project, agent, harness string, worker bool, err error) {
	return sessionIdentityQuery(s.db, session)
}

func (s *Store) resolveContext(session, callerOverride string, isRun bool) (resolvedContext, error) {
	project, agent, harness, worker, err := s.sessionIdentity(session)
	if err != nil {
		return resolvedContext{}, err
	}
	if harness == "cto" {
		project = ""
	}
	c, err := s.resolveRepoContext(project)
	if err != nil {
		return c, err
	}
	c.Project = project
	if protocol.IsOwner(harness) {
		return c, nil
	}
	if worker || isRun {
		c.CallerContext = true
		agent = callerOverride
		if !isRun {
			agent, err = dbsessions.On(s.db).WorkerCallerAgent(stmtCtx, session)
			if err != nil {
				return c, err
			}
		}
	}
	c.Agent = agent
	if c.Agent == "" {
		return c, nil
	}

	c.AgentCharter, err = s.EffectiveCharter(c.Repo, c.Agent)
	return c, err
}

func (c resolvedContext) agentText() string {
	if c.AgentCharter.Purpose == "" {
		return ""
	}
	heading := protocol.AgentCharterHeading
	if c.CallerContext {
		heading = protocol.CallerCharterHeading
	}
	return heading + "\npurpose: " + c.AgentCharter.Purpose
}

// joinDelegated adds the "Delegated authority" line after the agent charter.
// The result has no trailing newline: the daemon joins it before the notes.
func joinDelegated(charter, block string) string {
	charter = strings.TrimRight(charter, "\n")
	switch {
	case block == "":
		return charter
	case charter == "":
		return block
	}
	return charter + "\n" + block
}
