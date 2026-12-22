package shop

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// Только в тестах. Все успешные команды, блокировки, откаты и COMMIT
// выполняет настоящий PostgreSQL от имени shop_app.
type failingConnector struct {
	driver.Connector
	failSQL    string
	loseCommit bool
	hits       atomic.Int32
}

type failingConn struct {
	*stdlib.Conn
	fault *failingConnector
}

type failingTx struct {
	driver.Tx
	fault *failingConnector
}

func (c *failingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &failingConn{conn.(*stdlib.Conn), c}, nil
}

func (c *failingConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	if c.fault.failSQL != "" && strings.Contains(q, c.fault.failSQL) {
		c.fault.hits.Add(1)
		return nil, errors.New("запись прервана")
	}
	return c.Conn.ExecContext(ctx, q, args)
}

func (c *failingConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.Conn.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &failingTx{tx, c.fault}, nil
}

func (tx *failingTx) Commit() error {
	err := tx.Tx.Commit()
	if err == nil && tx.fault.loseCommit {
		tx.fault.hits.Add(1)
		return errors.New("потерян ответ после COMMIT")
	}
	return err
}

func (f *fixture) fail(fault *failingConnector) *Shop {
	cfg, err := pgx.ParseConfig("")
	if err != nil {
		f.t.Fatal(err)
	}
	fault.Connector = stdlib.GetConnector(*cfg)
	db := sql.OpenDB(fault)
	f.t.Cleanup(func() { db.Close() })
	return New(db, f.mock)
}

func TestAcceptFailureAndRestart(t *testing.T) {
	f := setup(t)
	p := f.create("restart", 10000, 201)
	e := f.event(p, "succeeded")
	fault := &failingConnector{failSQL: "INSERT INTO shop.inbox"}
	now := time.Now()
	if _, err := f.fail(fault).Accept(f.ctx, e, now, now, digest(e)); err == nil || fault.hits.Load() != 1 {
		t.Fatal(err)
	}
	f.check("SELECT count(*)=0 FROM shop.inbox WHERE event_id=$1", e.EventID)
	f.money(0, 0)
	f.accept(e, false)
	f.check("SELECT processed_at IS NULL FROM shop.inbox WHERE event_id=$1", e.EventID)
	f.money(0, 0)
	f.Shop = New(f.db, f.mock)
	stop := f.run()
	f.wait("SELECT processed_at IS NOT NULL AND result='credited' FROM shop.inbox WHERE event_id=$1", e.EventID)
	f.accept(e, true)
	stop()
	f.money(10000, 1)
}

func TestRollbackAndRetries(t *testing.T) {
	f := setup(t)
	p := f.create("rollback", 10000, 201)
	e := f.event(p, "succeeded")
	f.accept(e, false)
	fault := &failingConnector{failSQL: "UPDATE shop.inbox SET processed_at"}
	broken := f.fail(fault)
	for i := 1; i <= 3; i++ {
		if worked, err := broken.process(f.ctx); err != nil || !worked || int(fault.hits.Load()) != i {
			t.Fatal(worked, err, fault.hits.Load())
		}
		f.money(0, 0)
		f.check("SELECT status='pending' FROM shop.topups WHERE id=$1", p.TopupID)
		f.check(`SELECT tries=$2 AND result IS NULL AND processed_at IS NULL AND
			next_try_at>now() + CASE WHEN tries=3 THEN interval '28 seconds' ELSE interval '0 seconds' END
			FROM shop.inbox WHERE event_id=$1`, e.EventID, i)
		f.exec("UPDATE shop.inbox SET next_try_at=now() WHERE event_id=$1", e.EventID)
	}
	if worked, err := f.process(f.ctx); err != nil || !worked {
		t.Fatal(worked, err)
	}
	f.check("SELECT result='credited' AND tries=3 FROM shop.inbox WHERE event_id=$1", e.EventID)
	f.money(10000, 1)
}

func TestLostCommitAcknowledgements(t *testing.T) {
	f := setup(t)
	p := f.create("uncertain", 10000, 201)
	e := f.event(p, "succeeded")
	fault := &failingConnector{loseCommit: true}
	broken := f.fail(fault)
	now := time.Now()
	if _, err := broken.Accept(f.ctx, e, now, now, digest(e)); err == nil {
		t.Fatal("неподтверждённый приём")
	}
	f.accept(e, true)
	if worked, err := broken.process(f.ctx); err != nil || !worked || fault.hits.Load() != 2 {
		t.Fatal(worked, err, fault.hits.Load())
	}
	f.check("SELECT result='credited' AND processed_at IS NOT NULL AND tries=0 FROM shop.inbox WHERE event_id=$1", e.EventID)
	if worked, err := f.process(f.ctx); err != nil || worked {
		t.Fatal(worked, err)
	}
	f.money(10000, 1)
}
