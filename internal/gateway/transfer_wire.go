package gateway

import (
	"errors"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/transfer"
)

// The upload store lives in internal/transfer. This file keeps its one service
// on the gateway and forwards the names gateway code and tests already use.

const (
	MaxTransferBytes          = transfer.MaxTransferBytes
	MaxTransferStoragePerNode = transfer.MaxTransferStoragePerNode
	TransferRetention         = transfer.TransferRetention
)

// transfer returns the service, made once with callbacks that read the
// gateway's live fields, so a test clock set after start is still seen.
func (g *Gateway) transfer() *transfer.Service {
	g.transferOnce.Do(func() {
		g.transferSvc.Store(transfer.New(transfer.Deps{
			DB:      g.store.db,
			DataDir: g.opts.DataDir,
			Now: func() time.Time {
				if g.store != nil && g.store.now != nil {
					return g.store.now()
				}
				return time.Now()
			},
			Log: g.logLine,
		}))
	})
	return g.transferSvc.Load()
}

// wrapTransferErr maps the service's refusal to the gateway's Rejection.
func wrapTransferErr(err error) error {
	var rej transfer.Rejection
	if errors.As(err, &rej) {
		return Rejection(rej.Msg)
	}
	return err
}

func (g *Gateway) handleTransfer(nc *nodeConn, typ string, raw []byte) (any, error) {
	data, err := g.transfer().Handle(nc.id, typ, raw)
	return data, wrapTransferErr(err)
}

func (g *Gateway) findTransfers(nodeID string, names []string) (protocol.TransferFound, error) {
	out, err := g.transfer().Find(nodeID, names)
	return out, wrapTransferErr(err)
}

func (g *Gateway) sweepTransfersNow() { g.transfer().SweepNow() }
