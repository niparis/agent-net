// Package transfer stores file uploads on the gateway between two machines.
// Its SQL lives in internal/db/transfer; it imports the standard library, the
// protocol package and that domain package, so the gateway wires it in with a
// few forwarders.
package transfer

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	dbnodes "github.com/niparis/agent-net/internal/db/nodes"
	dbtransfer "github.com/niparis/agent-net/internal/db/transfer"
	"github.com/niparis/agent-net/internal/protocol"
)

// stmtCtx is the context of the domain package's statements.
var stmtCtx = context.Background()

const (
	// MaxTransferBytes is the largest upload one message may carry. A larger
	// file is refused at xfer.begin, before any part is stored.
	MaxTransferBytes int64 = 100 << 20
	// MaxTransferStoragePerNode caps the bytes one sending machine may keep
	// staged on the gateway. It is one maximum message (10 files of 100 MB),
	// so the cap never refuses a message the per-file limits allow, and one
	// machine cannot fill the gateway disk. A sender waits for a confirmation
	// or an expiry before staging the next maximum message.
	MaxTransferStoragePerNode int64 = 1 << 30
	// TransferRetention is how long stored parts live without a confirmation
	// from the receiving machine. After it the gateway deletes the bytes.
	TransferRetention = 7 * 24 * time.Hour
	// transferFolder holds the part files under the gateway data folder.
	transferFolder = "transfers"
)

// Rejection is a refusal caused by the caller breaking a rule, not a fault.
// The gateway maps it to its own Rejection type.
type Rejection struct{ Msg string }

func (r Rejection) Error() string { return r.Msg }

func reject(format string, args ...any) error {
	return Rejection{Msg: fmt.Sprintf(format, args...)}
}

func decode[T any](raw []byte) (T, error) {
	var v T
	err := json.Unmarshal(raw, &v)
	return v, err
}

// DB is the database the service reads and writes. The gateway passes its
// pooled store, so reads keep their routing.
type DB interface {
	QueryRow(query string, args ...any) *sql.Row
	Query(query string, args ...any) (*sql.Rows, error)
	Exec(query string, args ...any) (sql.Result, error)
	Begin() (*sql.Tx, error)
}

// Deps is what the service reads from its host.
type Deps struct {
	DB      DB
	DataDir string
	// Now is read on every call, so a test clock set later is seen. Nil
	// means time.Now.
	Now func() time.Time
	// Log writes one structured line. Nil means no log.
	Log func(event string, kv ...any)
}

// Service serves the xfer.* frames. One mutex keeps the parts of all links in
// order, so a finish cannot overtake a part and a sweep cannot run under a
// part that is being written.
type Service struct {
	deps Deps
	mu   sync.Mutex
}

// New makes a service over the given dependencies.
func New(deps Deps) *Service {
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.Log == nil {
		deps.Log = func(string, ...any) {}
	}
	return &Service{deps: deps}
}

// Find lists the finished uploads addressed to the calling machine under the
// given names.
func (s *Service) Find(nodeID string, names []string) (protocol.TransferFound, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.find(nodeID, names)
}

// transferRow is one row of the transfers table. The domain package reads the
// same columns in each of its transfer statements, so one struct serves them
// all.
type transferRow struct {
	ID         string
	Sender     string
	Receiver   string
	Name       string
	Size       int64
	Sha256     string
	PartSize   int64
	Parts      int64
	CreatedAt  int64
	ExpiresAt  int64
	FinishedAt int64
}

// transferByID reads one upload. A missing row is an error a caller may
// report as "unknown or expired".
func (s *Service) transferByID(id string) (transferRow, error) {
	row, err := dbtransfer.On(s.deps.DB).TransferByID(stmtCtx, id)
	return transferRow(row), err
}

// beginTransfer validates one xfer.begin and reserves its space. It refuses a
// receiver that is not enrolled and a sender over its storage cap.
func (s *Service) beginTransfer(sender string, p protocol.TransferBegin, now time.Time) (transferRow, error) {
	if p.Size <= 0 {
		return transferRow{}, reject("the upload size must be positive")
	}
	if p.Size > MaxTransferBytes {
		return transferRow{}, reject("the file is larger than the %d MB limit", MaxTransferBytes>>20)
	}
	sum := strings.ToLower(p.SHA256)
	if !validTransferSHA(sum) {
		return transferRow{}, reject("the whole sha256 must be 64 hexadecimal characters")
	}
	name := strings.TrimSpace(p.Name)
	if len(name) > 255 {
		return transferRow{}, reject("the file name is longer than 255 bytes")
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return transferRow{}, reject("the file name holds a control character")
		}
	}
	tx, err := s.deps.DB.Begin()
	if err != nil {
		return transferRow{}, err
	}
	defer tx.Rollback()
	q := dbtransfer.On(tx)
	var enrolled int64
	if enrolled, err = dbnodes.On(tx).EnrolledNodeCount(stmtCtx, p.Receiver); err != nil {
		return transferRow{}, err
	}
	if enrolled == 0 {
		return transferRow{}, reject("the receiver is not an enrolled machine")
	}
	var stored int64
	if stored, err = q.SenderStagedBytes(stmtCtx, sender); err != nil {
		return transferRow{}, err
	}
	if stored+p.Size > MaxTransferStoragePerNode {
		return transferRow{}, reject("this machine already has %d MB staged; the gateway storage limit is %d MB per machine, so wait for a receiver to confirm or for the parts to expire",
			stored>>20, MaxTransferStoragePerNode>>20)
	}
	row := transferRow{
		ID:        protocol.NewID("t"),
		Sender:    sender,
		Receiver:  p.Receiver,
		Name:      name,
		Size:      p.Size,
		Sha256:    sum,
		PartSize:  protocol.TransferPartSize,
		Parts:     (p.Size + int64(protocol.TransferPartSize) - 1) / int64(protocol.TransferPartSize),
		CreatedAt: now.UnixNano(),
		ExpiresAt: now.Add(TransferRetention).UnixNano(),
	}
	if err := q.InsertTransfer(stmtCtx, dbtransfer.InsertTransferParams{
		ID: row.ID, Sender: row.Sender, Receiver: row.Receiver, Name: row.Name,
		Size: row.Size, Sha256: row.Sha256, PartSize: row.PartSize, Parts: row.Parts,
		CreatedAt: row.CreatedAt, ExpiresAt: row.ExpiresAt,
	}); err != nil {
		return transferRow{}, err
	}
	return row, tx.Commit()
}

// transferState builds the answer to xfer.begin and xfer.status.
func (s *Service) transferState(row transferRow) (protocol.TransferState, error) {
	have, received, err := s.transferHave(row.ID)
	if err != nil {
		return protocol.TransferState{}, err
	}
	return protocol.TransferState{
		UploadID:  row.ID,
		Name:      row.Name,
		Receiver:  row.Receiver,
		PartSize:  int(row.PartSize),
		Parts:     int(row.Parts),
		Size:      row.Size,
		SHA256:    row.Sha256,
		Have:      have,
		Received:  received,
		Finished:  row.FinishedAt != 0,
		ExpiresAt: row.ExpiresAt / int64(time.Second),
	}, nil
}

type transferPartRecord struct {
	Idx  int    `json:"idx"`
	Size int64  `json:"size"`
	SHA  string `json:"sha256,omitempty"`
	At   int64  `json:"at,omitempty"`
}

// transferHave lists the stored part indexes and their total size.
func (s *Service) transferHave(id string) ([]int, int64, error) {
	raw, err := dbtransfer.On(s.deps.DB).TransferPartsReceived(stmtCtx, id)
	if err != nil {
		return nil, 0, err
	}
	var parts []transferPartRecord
	_ = json.Unmarshal([]byte(raw), &parts)
	have := make([]int, len(parts))
	var received int64
	for i, p := range parts {
		have[i] = p.Idx
		received += p.Size
	}
	return have, received, nil
}

// saveTransferPart records a part that is already on disk.
func (s *Service) saveTransferPart(id string, index int, size int64, sha string, now time.Time) error {
	q := dbtransfer.On(s.deps.DB)
	raw, err := q.TransferPartsReceived(stmtCtx, id)
	if err != nil {
		return err
	}
	var parts []transferPartRecord
	_ = json.Unmarshal([]byte(raw), &parts)
	updated := false
	for i := range parts {
		if parts[i].Idx == index {
			parts[i].Size, parts[i].SHA, parts[i].At = size, sha, now.UnixNano()
			updated = true
			break
		}
	}
	if !updated {
		parts = append(parts, transferPartRecord{Idx: index, Size: size, SHA: sha, At: now.UnixNano()})
		sort.Slice(parts, func(i, j int) bool { return parts[i].Idx < parts[j].Idx })
	}
	b, _ := json.Marshal(parts)
	return q.SetTransferPartsReceived(stmtCtx, dbtransfer.SetTransferPartsReceivedParams{PartsReceived: string(b), ID: id})
}

// markFinished records that the whole hash was checked.
func (s *Service) markFinished(id string, now time.Time) error {
	return dbtransfer.On(s.deps.DB).SetTransferFinished(stmtCtx, dbtransfer.SetTransferFinishedParams{FinishedAt: now.UnixNano(), ID: id})
}

// deleteTransferRows removes the bookkeeping of one upload.
func (s *Service) deleteTransferRows(id string) error {
	return dbtransfer.On(s.deps.DB).DeleteTransfer(stmtCtx, id)
}

// expiredTransfers lists the uploads whose retention has passed.
func (s *Service) expiredTransfers(now time.Time) ([]transferRow, error) {
	rows, err := dbtransfer.On(s.deps.DB).ExpiredTransfers(stmtCtx, now.UnixNano())
	if err != nil {
		return nil, err
	}
	out := make([]transferRow, len(rows))
	for i, row := range rows {
		out[i] = transferRow(row)
	}
	return out, nil
}

// Handle serves the xfer.* frames. One mutex keeps the parts of all
// links in order, so a finish cannot overtake a part and a sweep cannot run
// under a part that is being written.
func (s *Service) Handle(nodeID, typ string, raw []byte) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.sweepTransfers(); err != nil {
		s.deps.Log("error", "where", "transfer sweep", "err", err)
	}
	switch typ {
	case "xfer.begin":
		p, err := decode[protocol.TransferBegin](raw)
		if err != nil {
			return nil, reject("bad xfer.begin")
		}
		row, err := s.beginTransfer(nodeID, p, s.deps.Now())
		if err != nil {
			return nil, err
		}
		s.deps.Log("transfer.started", "upload", row.ID, "from", nodeID, "to", row.Receiver, "bytes", row.Size, "parts", row.Parts)
		return s.transferState(row)

	case "xfer.status":
		p, err := decode[protocol.TransferStatus](raw)
		if err != nil || p.UploadID == "" {
			return nil, reject("bad xfer.status")
		}
		row, err := s.transferOf(nodeID, p.UploadID, true)
		if err != nil {
			return nil, err
		}
		return s.transferState(row)

	case "xfer.part":
		p, err := decode[protocol.TransferPart](raw)
		if err != nil {
			return nil, reject("bad xfer.part")
		}
		return s.storeTransferPart(nodeID, p)

	case "xfer.finish":
		p, err := decode[protocol.TransferFinish](raw)
		if err != nil || p.UploadID == "" {
			return nil, reject("bad xfer.finish")
		}
		return s.finishTransfer(nodeID, p.UploadID)

	case "xfer.get":
		p, err := decode[protocol.TransferGet](raw)
		if err != nil || p.UploadID == "" {
			return nil, reject("bad xfer.get")
		}
		return s.getTransferPart(nodeID, p)

	case "xfer.find":
		p, err := decode[protocol.TransferFind](raw)
		if err != nil {
			return nil, reject("bad xfer.find")
		}
		if len(p.Names) == 0 || len(p.Names) > protocol.MaxFilesPerMessage {
			return nil, reject("xfer.find takes 1 to %d names", protocol.MaxFilesPerMessage)
		}
		return s.find(nodeID, p.Names)

	case "xfer.confirm":
		p, err := decode[protocol.TransferConfirm](raw)
		if err != nil || p.UploadID == "" {
			return nil, reject("bad xfer.confirm")
		}
		row, err := s.transferOf(nodeID, p.UploadID, false)
		if err != nil {
			return nil, err
		}
		if err := s.purgeTransfer(row.ID); err != nil {
			return nil, err
		}
		s.deps.Log("transfer.confirmed", "upload", row.ID, "from", row.Sender, "to", nodeID, "bytes", row.Size)
		return protocol.TransferConfirmed{UploadID: row.ID, Deleted: true}, nil
	}
	return nil, reject("unknown frame type %q", typ)
}

// find lists the finished uploads addressed to the calling machine
// under the given names. Only the receiver sees them, as with xfer.get.
func (s *Service) find(nodeID string, names []string) (protocol.TransferFound, error) {
	out := protocol.TransferFound{Uploads: []protocol.TransferState{}}
	rows, err := dbtransfer.On(s.deps.DB).FindTransfers(stmtCtx, dbtransfer.FindTransfersParams{Receiver: nodeID, Names: names})
	if err != nil {
		return out, err
	}
	// FindTransfers reads the whole list and closes its rows before it returns,
	// and transferState reads the parts on the same pool: a one-connection pool
	// would wait for the connection an open list holds.
	for _, row := range rows {
		st, err := s.transferState(transferRow(row))
		if err != nil {
			return out, err
		}
		out.Uploads = append(out.Uploads, st)
	}
	return out, nil
}

// transferOf loads one upload and checks that this machine may act on it. The
// sender may upload and resume; only the receiver may download and confirm.
func (s *Service) transferOf(nodeID, id string, sender bool) (transferRow, error) {
	if !validTransferID(id) {
		return transferRow{}, reject("unknown or expired upload %q", id)
	}
	row, err := s.transferByID(id)
	if errors.Is(err, sql.ErrNoRows) {
		return transferRow{}, reject("unknown or expired upload %q", id)
	}
	if err != nil {
		return transferRow{}, err
	}
	if (sender && row.Sender != nodeID) || (!sender && row.Receiver != nodeID) {
		role := "receiving"
		if sender {
			role = "sending"
		}
		return transferRow{}, reject("only the %s machine may do that", role)
	}
	return row, nil
}

// transferPartSize is the expected byte count of one part.
func transferPartSize(row transferRow, index int) int64 {
	if int64(index) == row.Parts-1 {
		return row.Size - (row.Parts-1)*row.PartSize
	}
	return row.PartSize
}

func (s *Service) storeTransferPart(nodeID string, p protocol.TransferPart) (any, error) {
	row, err := s.transferOf(nodeID, p.UploadID, true)
	if err != nil {
		return nil, err
	}
	if row.FinishedAt != 0 {
		return nil, reject("this upload is already finished")
	}
	if p.Index < 0 || int64(p.Index) >= row.Parts {
		return nil, reject("part %d is outside 0 to %d", p.Index, row.Parts-1)
	}
	want := transferPartSize(row, p.Index)
	if int64(len(p.Data)) != want {
		return nil, reject("part %d is %d bytes, want %d", p.Index, len(p.Data), want)
	}
	sum := sha256.Sum256(p.Data)
	got := hex.EncodeToString(sum[:])
	if got != strings.ToLower(p.SHA256) {
		return nil, reject("part %d checksum does not match", p.Index)
	}
	if err := s.writeTransferPart(row.ID, p.Index, p.Data); err != nil {
		return nil, err
	}
	if err := s.saveTransferPart(row.ID, p.Index, want, got, s.deps.Now()); err != nil {
		return nil, err
	}
	have, received, err := s.transferHave(row.ID)
	if err != nil {
		return nil, err
	}
	return protocol.TransferPartResult{Have: len(have), Received: received}, nil
}

func (s *Service) finishTransfer(nodeID, id string) (any, error) {
	row, err := s.transferOf(nodeID, id, true)
	if err != nil {
		return nil, err
	}
	if row.FinishedAt == 0 {
		have, received, err := s.transferHave(row.ID)
		if err != nil {
			return nil, err
		}
		if int64(len(have)) != row.Parts || received != row.Size {
			return nil, reject("the upload is incomplete: %d of %d parts, %d of %d bytes", len(have), row.Parts, received, row.Size)
		}
		got, err := s.hashTransfer(row)
		if err != nil {
			return nil, err
		}
		if got != row.Sha256 {
			// A part matched its own checksum, so the declared whole hash or
			// one part from another upload is wrons. Drop it all rather than
			// keep bytes nobody can use.
			_ = s.purgeTransfer(row.ID)
			return nil, reject("the whole sha256 hash does not match; the upload was dropped")
		}
		if err := s.markFinished(row.ID, s.deps.Now()); err != nil {
			return nil, err
		}
		s.deps.Log("transfer.finished", "upload", row.ID, "from", row.Sender, "to", row.Receiver, "bytes", row.Size)
	}
	return protocol.TransferFinished{UploadID: row.ID, SHA256: row.Sha256, Size: row.Size}, nil
}

func (s *Service) getTransferPart(nodeID string, p protocol.TransferGet) (any, error) {
	row, err := s.transferOf(nodeID, p.UploadID, false)
	if err != nil {
		return nil, err
	}
	if row.FinishedAt == 0 {
		return nil, reject("this upload is not finished")
	}
	if p.Index < 0 || int64(p.Index) >= row.Parts {
		return nil, reject("part %d is outside 0 to %d", p.Index, row.Parts-1)
	}
	b, err := os.ReadFile(s.transferPartPath(row.ID, p.Index))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("part %d of upload %s is missing", p.Index, row.ID)
		}
		return nil, err
	}
	sum := sha256.Sum256(b)
	return protocol.TransferChunk{
		UploadID:    row.ID,
		Index:       p.Index,
		Parts:       int(row.Parts),
		Size:        row.Size,
		SHA256:      hex.EncodeToString(sum[:]),
		TotalSHA256: row.Sha256,
		Data:        b,
	}, nil
}

// hashTransfer reads the stored parts in order and hashes them.
func (s *Service) hashTransfer(row transferRow) (string, error) {
	h := sha256.New()
	for i := 0; i < int(row.Parts); i++ {
		b, err := os.ReadFile(s.transferPartPath(row.ID, i))
		if err != nil {
			return "", err
		}
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (s *Service) transferPartPath(id string, index int) string {
	return filepath.Join(s.transferFolderPath(id), strconv.Itoa(index))
}

func (s *Service) transferFolderPath(id string) string {
	return filepath.Join(s.deps.DataDir, transferFolder, id)
}

func (s *Service) writeTransferPart(id string, index int, data []byte) error {
	dir := s.transferFolderPath(id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp := filepath.Join(dir, "."+strconv.Itoa(index)+".tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, strconv.Itoa(index)))
}

func (s *Service) removeTransferFiles(id string) error {
	if !validTransferID(id) {
		return reject("unknown or expired upload %q", id)
	}
	if err := os.RemoveAll(s.transferFolderPath(id)); err != nil {
		return err
	}
	return nil
}

func (s *Service) purgeTransfer(id string) error {
	_ = s.removeTransferFiles(id)
	return s.deleteTransferRows(id)
}

// sweepTransfers deletes the uploads whose retention passed. A removal that
// fails keeps the row, so the next sweep tries again and the bytes stay
// counted against the sender's cap.
func (s *Service) sweepTransfers() error {
	rows, err := s.expiredTransfers(s.deps.Now())
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err := s.purgeTransfer(row.ID); err != nil {
			return err
		}
		s.deps.Log("transfer.expired", "upload", row.ID, "from", row.Sender, "to", row.Receiver, "bytes", row.Size)
	}
	return nil
}

// SweepNow takes the transfer lock for the maintenance loop.
func (s *Service) SweepNow() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.sweepTransfers(); err != nil {
		s.deps.Log("error", "where", "transfer sweep", "err", err)
	}
}

func validTransferSHA(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// validTransferID accepts only the shape protocol.NewID("t") makes, so an id
// from a frame can never name a path outside the transfer folder.
func validTransferID(id string) bool {
	if len(id) != 18 || !strings.HasPrefix(id, "t_") {
		return false
	}
	_, err := hex.DecodeString(id[2:])
	return err == nil
}
