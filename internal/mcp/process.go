package mcp

import (
	"context"
	"os"
	"sync"
	"sync/atomic"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type commandTransport struct {
	sdk.CommandTransport
	active *atomic.Pointer[commandConnection]
}

func (t commandTransport) Connect(ctx context.Context) (sdk.Connection, error) {
	conn, err := t.CommandTransport.Connect(ctx)
	if err != nil {
		return nil, err
	}
	connection := &commandConnection{Connection: conn, process: t.Command.Process, active: t.active}
	t.active.Store(connection)
	return connection, nil
}

type commandConnection struct {
	sdk.Connection
	process  *os.Process
	once     sync.Once
	killOnce sync.Once
	active   *atomic.Pointer[commandConnection]
	err      error
}

func (c *commandConnection) kill() { c.killOnce.Do(func() { killProcessGroup(c.process) }) }

func (c *commandConnection) Close() error {
	c.once.Do(func() {
		defer c.active.CompareAndSwap(c, nil)
		defer c.kill()
		c.err = c.Connection.Close()
	})
	return c.err
}
