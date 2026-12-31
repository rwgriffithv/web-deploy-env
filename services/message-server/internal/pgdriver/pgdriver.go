// Package pgdriver wraps pgx/v5's database/sql connector with the small
// compatibility layer the existing store queries need: question-mark
// placeholders are rewritten to PostgreSQL positional parameters, driver
// results are normalized to the service's int64 epoch/bool-as-int domain
// types, and int64 timestamps can be bound as timestamptz through Epoch.
package pgdriver

import (
	"context"
	"database/sql/driver"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// Epoch binds an int64 Unix-second timestamp as a PostgreSQL timestamptz.
type Epoch int64

// Value implements driver.Valuer.
func (e Epoch) Value() (driver.Value, error) {
	return time.Unix(int64(e), 0).UTC(), nil
}

// TS converts Unix seconds to a timestamptz bind value.
func TS(seconds int64) Epoch { return Epoch(seconds) }

// NewConnector builds a wrapper around a pgx standard-library connector.
func NewConnector(config pgx.ConnConfig) driver.Connector {
	return &connector{base: stdlib.GetConnector(config)}
}

type connector struct {
	base driver.Connector
}

func (c *connector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.base.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &wrappedConn{Conn: conn}, nil
}

func (c *connector) Driver() driver.Driver { return &wrappedDriver{c.base.Driver()} }

type wrappedDriver struct{ base driver.Driver }

func (d *wrappedDriver) Open(name string) (driver.Conn, error) {
	conn, err := d.base.Open(name)
	if err != nil {
		return nil, err
	}
	return &wrappedConn{Conn: conn}, nil
}

type wrappedConn struct {
	driver.Conn
}

func (c *wrappedConn) Prepare(query string) (driver.Stmt, error) {
	stmt, err := c.Conn.Prepare(rewrite(query))
	if err != nil {
		return nil, err
	}
	return &wrappedStmt{Stmt: stmt}, nil
}

func (c *wrappedConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	var (
		stmt driver.Stmt
		err  error
	)
	if p, ok := c.Conn.(driver.ConnPrepareContext); ok {
		stmt, err = p.PrepareContext(ctx, rewrite(query))
	} else {
		stmt, err = c.Conn.Prepare(rewrite(query))
	}
	if err != nil {
		return nil, err
	}
	return &wrappedStmt{Stmt: stmt}, nil
}

func (c *wrappedConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if exec, ok := c.Conn.(driver.ExecerContext); ok {
		return exec.ExecContext(ctx, rewrite(query), args)
	}
	stmt, err := c.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stmt.Close() }()
	if s, ok := stmt.(driver.StmtExecContext); ok {
		return s.ExecContext(ctx, args)
	}
	values := make([]driver.Value, len(args))
	for i := range args {
		values[i] = args[i].Value
	}
	return stmt.Exec(values)
}

func (c *wrappedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if q, ok := c.Conn.(driver.QueryerContext); ok {
		rows, err := q.QueryContext(ctx, rewrite(query), args)
		if err != nil {
			return nil, err
		}
		return &wrappedRows{Rows: rows}, nil
	}
	stmt, err := c.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stmt.Close() }()
	if s, ok := stmt.(driver.StmtQueryContext); ok {
		rows, err := s.QueryContext(ctx, args)
		if err != nil {
			return nil, err
		}
		return &wrappedRows{Rows: rows}, nil
	}
	values := make([]driver.Value, len(args))
	for i := range args {
		values[i] = args[i].Value
	}
	rows, err := stmt.Query(values)
	if err != nil {
		return nil, err
	}
	return &wrappedRows{Rows: rows}, nil
}

func (c *wrappedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if b, ok := c.Conn.(driver.ConnBeginTx); ok {
		return b.BeginTx(ctx, opts)
	}
	return c.Conn.Begin()
}

func (c *wrappedConn) Ping(ctx context.Context) error {
	if p, ok := c.Conn.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c *wrappedConn) ResetSession(ctx context.Context) error {
	if r, ok := c.Conn.(driver.SessionResetter); ok {
		return r.ResetSession(ctx)
	}
	return nil
}

func (c *wrappedConn) IsValid() bool {
	if v, ok := c.Conn.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

type wrappedStmt struct {
	driver.Stmt
}

func (s *wrappedStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.Stmt.Exec(args)
}

func (s *wrappedStmt) Query(args []driver.Value) (driver.Rows, error) {
	rows, err := s.Stmt.Query(args)
	if err != nil {
		return nil, err
	}
	return &wrappedRows{Rows: rows}, nil
}

func (s *wrappedStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if e, ok := s.Stmt.(driver.StmtExecContext); ok {
		return e.ExecContext(ctx, args)
	}
	values := make([]driver.Value, len(args))
	for i := range args {
		values[i] = args[i].Value
	}
	return s.Stmt.Exec(values)
}

func (s *wrappedStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	var (
		rows driver.Rows
		err  error
	)
	if q, ok := s.Stmt.(driver.StmtQueryContext); ok {
		rows, err = q.QueryContext(ctx, args)
	} else {
		values := make([]driver.Value, len(args))
		for i := range args {
			values[i] = args[i].Value
		}
		rows, err = s.Stmt.Query(values)
	}
	if err != nil {
		return nil, err
	}
	return &wrappedRows{Rows: rows}, nil
}

type wrappedRows struct {
	driver.Rows
}

func (r *wrappedRows) Next(dest []driver.Value) error {
	err := r.Rows.Next(dest)
	if err != nil {
		if err == io.EOF {
			return io.EOF
		}
		return err
	}
	for i, value := range dest {
		switch typed := value.(type) {
		case time.Time:
			dest[i] = typed.Unix()
		case time.Duration:
			dest[i] = int64(typed)
		case bool:
			if typed {
				dest[i] = int64(1)
			} else {
				dest[i] = int64(0)
			}
		}
	}
	return nil
}

// rewrite converts ? placeholders to $1..$n while ignoring question marks in
// quoted strings, identifiers, dollar-quoted strings, and comments.
func rewrite(query string) string {
	var out strings.Builder
	out.Grow(len(query) + 8)
	count := 0

	for i := 0; i < len(query); {
		ch := query[i]
		switch {
		case ch == '\'':
			start := i
			i++
			for i < len(query) {
				if query[i] == '\'' {
					if i+1 < len(query) && query[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				if query[i] == '\\' && i+1 < len(query) {
					i += 2
					continue
				}
				i++
			}
			out.WriteString(query[start:i])
		case ch == '"':
			start := i
			i++
			for i < len(query) {
				if query[i] == '"' {
					if i+1 < len(query) && query[i+1] == '"' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			out.WriteString(query[start:i])
		case ch == '-' && i+1 < len(query) && query[i+1] == '-':
			start := i
			i += 2
			for i < len(query) && query[i] != '\n' {
				i++
			}
			out.WriteString(query[start:i])
		case ch == '/' && i+1 < len(query) && query[i+1] == '*':
			start := i
			i += 2
			depth := 1
			for i < len(query) && depth > 0 {
				if query[i] == '/' && i+1 < len(query) && query[i+1] == '*' {
					depth++
					i += 2
				} else if query[i] == '*' && i+1 < len(query) && query[i+1] == '/' {
					depth--
					i += 2
				} else {
					i++
				}
			}
			out.WriteString(query[start:i])
		case ch == '$':
			j := i + 1
			for j < len(query) && query[j] >= '0' && query[j] <= '9' {
				j++
			}
			if j < len(query) && query[j] == '$' {
				tag := query[i : j+1]
				end := strings.Index(query[j+1:], tag)
				if end >= 0 {
					end = j + 1 + end + len(tag)
					out.WriteString(query[i:end])
					i = end
					continue
				}
			}
			out.WriteByte(ch)
			i++
		case ch == '?':
			count++
			fmt.Fprintf(&out, "$%d", count)
			i++
		default:
			out.WriteByte(ch)
			i++
		}
	}
	return out.String()
}
