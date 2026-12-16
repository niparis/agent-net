package org

import (
	"context"
	"database/sql"
	"errors"

	dborg "github.com/niparis/agent-net/internal/db/org"
	"github.com/niparis/agent-net/internal/protocol"
)

// The session tree is right because the writes keep it right (decision 0193,
// I1 to I3). Every write that can change who leads an Agent calls keepLeadTx
// for that Agent in its own transaction: a new session, an Agent change, a
// lead_set, a stop, an archive, a replace and a lead whose folder is gone.
// Nothing repairs the tree later, and nothing asks the CTO which session leads.

// LeadCandidateSQL is the condition, on sessions alias s, that a session may
// be the lead session of the Agent given as its one argument: a lasting
// session of that Agent, not archived or replaced, not the owner, the CTO, a
// bot or a merger.
var LeadCandidateSQL = dborg.LeadCandidateSQL

// LeadCandidateOfSQL is LeadCandidateSQL for the Agent the SQL expression
// agent names, so the tree self-check reads the same condition in a join.
// The test that merger_session is not empty lets SQLite use the partial
// index repos_merger_session instead of scanning repos for each session.
func LeadCandidateOfSQL(agent string) string {
	return dborg.LeadCandidateOfSQL(agent)
}

// keepLeadTx holds I1 for one Agent. An Agent that leads nothing has no lead
// session. An Agent that leads something keeps its lead session while that
// session is online and not stopped. Otherwise the lead goes to a live
// session of the Agent, in this order: the session that replaced the old
// lead, the one the owner used last, the oldest. Offline sessions never take
// the lead (I4); an offline lead with no live session to follow it stays
// the lead until it is archived or replaced, so a lead that is away does not
// leave its members without a parent. An offline lead whose folder is gone
// cannot come back, so a member Agent's session may follow it too.
func (s *Store) KeepLeadTx(q ReadWriter, agent string) error {
	if agent == "" || agent == "cto" {
		return nil
	}
	pin, gone, err := dborg.AgentLeadPin(q, agent)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	leads, err := AgentLeadsAnythingQ(q, agent)
	if err != nil {
		return err
	}
	if !leads {
		if pin == "" {
			return nil
		}
		return dborg.ClearAgentLeadSession(q, agent)
	}
	next, err := dborg.LeadCandidateSession(q, agent, pin)
	if errors.Is(err, sql.ErrNoRows) && gone {
		next, err = AdoptMemberSessionTx(q, agent)
	}
	if errors.Is(err, sql.ErrNoRows) {
		if pin == "" {
			return nil
		}
		kept, err := dborg.LeadSessionStillCandidate(q, pin, agent)
		if err != nil || kept {
			return err
		}
		return dborg.ClearAgentLeadSession(q, agent)
	}
	if err != nil || next == pin {
		return err
	}
	if err = s.SetAgentLeadSessionTx(q, agent, next); err != nil {
		return err
	}
	if gone {
		s.logf("lead.moved", "agent", agent, "from", pin, "to", next, "reason", "folder_gone")
	}
	return nil
}

// AdoptMemberSessionTx moves a live member session of a Repo the Agent leads
// into that Agent, so it can lead: the one the owner used last, else the
// oldest. It returns sql.ErrNoRows when there is none.
func AdoptMemberSessionTx(q ReadWriter, lead string) (string, error) {
	id, err := dborg.MemberSessionToAdopt(q, lead)
	if err != nil {
		return "", err
	}
	err = dborg.AssignSessionAgent(q, id, lead)
	return id, err
}

// takeGoneLeadTx runs for a session that just came online: it may be the first
// one able to follow a lead whose folder is gone.
func (s *Store) TakeGoneLeadTx(q ReadWriter, session string) error {
	agents, err := dborg.AgentsFollowingGoneLead(q, session)
	if err != nil {
		return err
	}
	for _, agent := range agents {
		if err := s.KeepLeadTx(q, agent); err != nil {
			return err
		}
	}
	return nil
}

// OfflineLeads lists the offline lead sessions of one machine, which only that
// machine can check for a folder.
func (s *Store) OfflineLeads(nodeID string) ([]protocol.OfflineLead, error) {
	found, err := dborg.OfflineLeads(s.db, nodeID)
	if err != nil {
		return nil, err
	}
	var out []protocol.OfflineLead
	for _, l := range found {
		out = append(out, protocol.OfflineLead{SessionID: l.SessionID, Cwd: l.Cwd, FolderGone: l.FolderGone})
	}
	return out, nil
}

// ReportLeadFolders records what a machine found about the folders of its
// offline lead sessions, and moves the lead off each one whose folder is now
// gone (keepLeadTx), all in one transaction. Only a change acts, so a lead_set
// that names such a session is not undone by the next report. Nothing is
// archived or deleted.
func (s *Store) ReportLeadFolders(nodeID string, gone map[string]bool) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for session, isGone := range gone {
		at := int64(0)
		if isGone {
			at = s.now().UnixNano()
		}
		changed, err := dborg.SetLeadFolderGone(tx, session, nodeID, isGone, at)
		if err != nil {
			return err
		}
		if !changed || !isGone {
			continue
		}
		agents, err := dborg.AgentsPinnedTo(tx, session)
		if err != nil {
			return err
		}
		for _, agent := range agents {
			if err := s.KeepLeadTx(tx, agent); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// keepLeadOfSessionTx runs keepLeadTx for the Agent a session holds now.
func (s *Store) KeepLeadOfSessionTx(q ReadWriter, session string) error {
	agent, err := dborg.SessionAgent(q, session)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.KeepLeadTx(q, agent)
}

// LeadingAgentsSQL lists the Agents that lead something: the lead of a live
// Repo (decision 0205). Only such an Agent gets a lead session pinned, and the
// session tree (sessionParent) reads the same list.
var LeadingAgentsSQL = dborg.LeadingAgentsSQL

// AgentLeadsAnythingQ says whether an Agent is in LeadingAgentsSQL.
func AgentLeadsAnythingQ(q Querier, agent string) (bool, error) {
	return dborg.AgentLeadsAnything(q, agent)
}

// LeadHeldQ says whether a lead Agent has a lead session that a new session
// must not take the Agent from: pinned, of that Agent, not archived, replaced,
// stopped or without its folder. An offline lead still counts, so a session started while the
// lead is away joins as a member and does not take the lead (I2).
func LeadHeldQ(q Querier, agent, excludeSession string) (bool, error) {
	return dborg.LeadHeld(q, agent, excludeSession)
}

// memberAgentTx returns the member Agent of a Repo (I2): the one it has
// (MemberAgentQ), or else "<repo>-agent", created at once. Its sessions sit in
// the Repo, so it reports to the Repo's lead Agent.
func (s *Store) MemberAgentTx(q ReadWriter, repoID, leadAgentID string) (string, error) {
	existing, err := MemberAgentQ(q, repoID, leadAgentID)
	if err != nil || existing != "" {
		return existing, err
	}
	member := repoID + "-agent"
	return member, dborg.UpsertMemberAgent(q, member, s.now().UnixNano())
}

// MemberAgentQ is the member Agent a Repo already has: the Agent named like
// the Repo, or "<repo>-agent", or another Agent already working in the Repo, as
// long as it leads nothing. Empty when it has none.
func MemberAgentQ(q Querier, repoID, leadAgentID string) (string, error) {
	for _, cand := range []string{repoID, repoID + "-agent"} {
		ok, err := dborg.MemberAgentExists(q, cand, leadAgentID)
		if err != nil {
			return "", err
		}
		if ok {
			return cand, nil
		}
	}
	existing, err := dborg.MemberAgentOfRepo(q, repoID, leadAgentID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return existing, err
}

// RepoLeadQ is the Repo's lead Agent and whether it already has a lead session.
func RepoLeadQ(q Querier, repoID, excludeSession string) (lead string, held bool, err error) {
	lead, err = dborg.RepoLeadAgent(q, repoID)
	if errors.Is(err, sql.ErrNoRows) || lead == "" {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	held, err = LeadHeldQ(q, lead, excludeSession)
	return lead, held, err
}

// defaultSessionAgentQ picks the Agent of a new lasting session in repoID that
// was not started for a named Agent (I2): the Repo's lead Agent while it has
// no lead session, else the Repo's member Agent.
func (s *Store) DefaultSessionAgentQ(q ReadWriter, repoID, excludeSession string) (string, error) {
	if repoID == "" {
		return "", nil
	}
	lead, held, err := RepoLeadQ(q, repoID, excludeSession)
	if err != nil || !held {
		return lead, err
	}
	return s.MemberAgentTx(q, repoID, lead)
}

// newSessionAgent is defaultSessionAgentQ for a read before the session exists:
// it writes nothing. A member Agent that is not created yet has no charter, so
// it is empty here.
func (s *Store) NewSessionAgent(repoID string) (string, error) {
	lead, held, err := RepoLeadQ(s.db, repoID, "")
	if err != nil || !held {
		return lead, err
	}
	return MemberAgentQ(s.db, repoID, lead)
}

// assignDefaultSessionAgentsQ gives the matching sessions with no Agent their
// default Agent, and keeps I1 for each Agent it hands out.
func (s *Store) AssignDefaultSessionAgentsQ(q ReadWriter, where string, args ...any) error {
	targets, err := dborg.UnassignedSessions(q, where, args...)
	if err != nil {
		return err
	}
	for _, t := range targets {
		agent, err := s.DefaultSessionAgentQ(q, t.Repo, t.ID)
		if err != nil {
			return err
		}
		if agent == "" {
			continue
		}
		if err := dborg.AssignUnassignedSessionAgent(q, t.ID, agent); err != nil {
			return err
		}
		if err := s.KeepLeadTx(q, agent); err != nil {
			return err
		}
	}
	return nil
}

// ArchiveSubagentSession takes back a session the daemon registered for a
// conversation that the harness later named as a subagent. A subagent is never
// a main session, so it goes offline and archived, and a lead seat it took
// passes to a live session of its Agent or is left empty (I1). It runs for a
// session of the calling machine only, and asking twice changes nothing.
func (s *Store) ArchiveSubagentSession(nodeID, session string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	row, err := dborg.New(tx).SessionNodeHarnessWorker(context.Background(), session)
	if errors.Is(err, sql.ErrNoRows) {
		return reject("unknown session %s", session)
	}
	if err != nil {
		return err
	}
	node, harness, worker := row.NodeID, row.Harness, row.Worker
	if node != nodeID {
		return reject("only the machine that holds a session can archive it as a subagent")
	}
	if harness != "agy" || worker != "" {
		return reject("only an agy main conversation is archived as a subagent")
	}
	if err = dborg.New(tx).ArchiveSubagent(context.Background(), dborg.ArchiveSubagentParams{ArchivedAt: s.now().UnixNano(), ID: session}); err != nil {
		return err
	}
	if err = s.KeepLeadOfSessionTx(tx, session); err != nil {
		return err
	}
	return tx.Commit()
}
