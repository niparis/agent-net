package gateway

import "github.com/niparis/agent-net/internal/protocol"

// askLead is the lead of a member session (decision 0205): the session it
// sits under in the Sessions tree, when that is not the CTO. A member sends
// its owner questions and the merges it cannot do to this lead.
type askLead struct {
	// name is the Repo of the member, as the texts name the scope.
	name        string
	leadAgent   string
	leadSession string
}

// askLeadOf finds the lead of a member session. ok is false for a session
// whose lead is the CTO or that has no lead, and for the owner, the CTO and
// workers (which their caller answers).
func (s *Store) askLeadOf(session string) (t askLead, ok bool, err error) {
	return askLeadIn(s.db, session)
}

// askLeadIn is askLeadOf on any reader, so a caller inside a transaction
// reads through it.
func askLeadIn(q leadDB, session string) (t askLead, ok bool, err error) {
	i, _, err := sessionLeadInfoQ(q, session)
	if err != nil || i.isWorker || protocol.IsOwner(i.harness) || i.harness == "cto" || session == i.cto ||
		i.lead == "" || i.lead == i.cto || i.lead == session {
		return t, false, err
	}
	return askLead{name: i.repoName, leadAgent: i.repoLeadAgent, leadSession: i.lead}, true, nil
}
