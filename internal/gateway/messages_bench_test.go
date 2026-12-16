package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

func BenchmarkMessagesPageGenerated(b *testing.B) {
	s, _ := newTestStore(b)
	node, _, err := s.CreateNode("bench", "linux")
	if err != nil {
		b.Fatal(err)
	}
	session, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "bench", Name: "bench"})
	if err != nil {
		b.Fatal(err)
	}
	peer := "peer"
	_, err = s.db.Exec(`WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x < 50000)
 INSERT INTO messages (id,conversation_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state)
 SELECT printf('m_%d',x),'conv',?,CASE WHEN x % 100 = 0 THEN ? ELSE 'other' END,'message',CASE WHEN x % 10 = 0 THEN ? ELSE 'short body' END,0,printf('key_%d',x),x,x+100,'stored' FROM n`, session, peer, strings.Repeat("x", 10240))
	if err != nil {
		b.Fatal(err)
	}
	measureMessagesStages(b, s, session, "")
	measureMessagesStages(b, s, session, peer)
	for _, tc := range []struct{ name, peer string }{{"without_peer", ""}, {"with_peer", peer}} {
		b.Run(tc.name, func(b *testing.B) {
			q := protocol.QueryMessages{SessionID: session, Peer: tc.peer, Limit: 200, Offset: 400}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, _, err := s.MessagesPage(node, q); err != nil {
					b.Fatal(fmt.Errorf("messages: %w", err))
				}
			}
		})
	}
}

func measureMessagesStages(b *testing.B, s *Store, session, peer string) {
	b.Helper()
	input, _ := json.Marshal(protocol.QueryMessages{SessionID: session, Peer: peer, Limit: 200, Offset: 400})
	start := time.Now()
	var q protocol.QueryMessages
	if err := json.Unmarshal(input, &q); err != nil {
		b.Fatal(err)
	}
	decode := time.Since(start)
	cte, args := sessionMessagesMatchedPeerSQL(session, "", peer, nil)
	start = time.Now()
	conn, err := s.db.Reader(cte).Conn(context.Background())
	if err != nil {
		b.Fatal(err)
	}
	defer conn.Close()
	wait := time.Since(start)
	start = time.Now()
	var total int
	if err := conn.QueryRowContext(context.Background(), cte+` SELECT count(*) FROM matched`, args...).Scan(&total); err != nil {
		b.Fatal(err)
	}
	count := time.Since(start)
	start = time.Now()
	args = append(args, q.Limit, q.Offset)
	rows, err := conn.QueryContext(context.Background(), cte+msgSelect+` JOIN matched ON matched.rid=m.rowid WHERE 1=1 ORDER BY m.created_at DESC, m.rowid DESC LIMIT ? OFFSET ?`, args...)
	if err != nil {
		b.Fatal(err)
	}
	query := time.Since(start)
	start = time.Now()
	var messages []protocol.Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			b.Fatal(err)
		}
		messages = append(messages, m)
	}
	if err := rows.Err(); err != nil {
		b.Fatal(err)
	}
	rows.Close()
	scan := time.Since(start)
	start = time.Now()
	if _, err := json.Marshal(messages); err != nil {
		b.Fatal(err)
	}
	encode := time.Since(start)
	b.Logf("peer=%t total=%d decode=%s connection_wait=%s count=%s query=%s scan=%s encode=%s", peer != "", total, decode, wait, count, query, scan, encode)
}
