package sqlitedrv

// extern void sqlite3_interrupt(void*); // linked in by mattn/go-sqlite3
import "C"

import (
	"context"
	"database/sql/driver"
	"reflect"
	"time"
	"unsafe"

	"github.com/mattn/go-sqlite3"
)

// interruptEvery is the pause between two attempts to stop a statement.
const interruptEvery = 50 * time.Millisecond

// conn stops a statement whose context has ended for sure. The driver interrupts it only once, which does nothing
// if the statement is not running yet at that moment: it would then go on to its end, for minutes among millions of
// overflights. Statements that were prepared beforehand are not covered; none of ours is long.
type conn struct {
	*sqlite3.SQLiteConn
	db unsafe.Pointer // sqlite3*
}

func newConn(c *sqlite3.SQLiteConn) *conn {
	return &conn{c, reflect.ValueOf(c).Elem().FieldByName("db").UnsafePointer()}
}

// watch interrupts what runs on the connection again and again once ctx has ended, until end is called.
func (c *conn) watch(ctx context.Context) (end func()) {
	ended, gone := make(chan struct{}), make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(gone)
		t := time.NewTicker(interruptEvery)
		defer t.Stop()
		for {
			select {
			case <-ended:
				return
			case <-t.C:
				C.sqlite3_interrupt(c.db)
			}
		}
	})
	return func() {
		if !stop() {
			close(ended)
			<-gone // never an interrupt for the next statement
		}
	}
}

func (c *conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	defer c.watch(ctx)()
	return c.SQLiteConn.ExecContext(ctx, query, args)
}

func (c *conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	end := c.watch(ctx)
	r, err := c.SQLiteConn.QueryContext(ctx, query, args)
	if err != nil {
		end()
		return nil, err
	}
	return &rows{r.(*sqlite3.SQLiteRows), end}, nil
}

// rows are read while the statement runs, so it is watched until they are closed.
type rows struct {
	*sqlite3.SQLiteRows
	end func()
}

func (r *rows) Close() error {
	if r.end != nil {
		r.end()
		r.end = nil
	}
	return r.SQLiteRows.Close()
}
