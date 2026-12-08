package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/netsec"
)

func openPostgres(dsn string, dialCheck func(net.IP) error) (*sql.DB, error) {
	// The migration CLI intentionally does not load a serving configuration.
	// Bind its immutable ceiling too, before pgx can open a connection.
	if err := netsec.BindBootProfile(); err != nil {
		return nil, err
	}
	fullLocal := netsec.FullLocal()
	if !fullLocal && dialCheck == nil {
		return sql.Open("pgx", dsn)
	}
	connCfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		// The parse error may quote the DSN, password included.
		return nil, errors.New("store.postgres_dsn cannot be parsed")
	}
	if fullLocal {
		// Keep pgx's parsed TLS, SNI and fallback settings. Resolve only inside
		// the guarded actual dial, rather than leaking a preliminary DNS query.
		connCfg.LookupFunc = func(_ context.Context, host string) ([]string, error) { return []string{host}, nil }
		connCfg.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
			if dialCheck != nil && !strings.HasPrefix(network, "unix") {
				if host, _, err := net.SplitHostPort(address); err == nil {
					if ip := parseHostIP(host); ip != nil {
						if checkErr := dialCheck(ip); checkErr != nil {
							return nil, fmt.Errorf("postgres target %s: %w", ip, checkErr)
						}
					}
				}
			}
			conn, err := netsec.DialContext(ctx, network, address)
			if err != nil || dialCheck == nil || strings.HasPrefix(network, "unix") {
				return conn, err
			}
			tcpAddr, ok := conn.RemoteAddr().(*net.TCPAddr)
			if !ok || tcpAddr.IP == nil {
				_ = conn.Close()
				return nil, fmt.Errorf("postgres peer address %v cannot be verified", conn.RemoteAddr())
			}
			if checkErr := dialCheck(tcpAddr.IP); checkErr != nil {
				_ = conn.Close()
				return nil, fmt.Errorf("postgres peer %s: %w", tcpAddr.IP, checkErr)
			}
			return conn, nil
		}
		return stdlib.OpenDB(*connCfg), nil
	}

	origLookup := connCfg.LookupFunc
	if origLookup == nil {
		origLookup = net.DefaultResolver.LookupHost
	}
	connCfg.LookupFunc = func(ctx context.Context, host string) ([]string, error) {
		addrs, err := origLookup(ctx, host)
		if err != nil {
			return nil, err
		}
		if len(addrs) == 0 {
			return nil, fmt.Errorf("postgres host %q resolved to no addresses", host)
		}
		for _, addr := range addrs {
			ip := parseHostIP(addr)
			if ip == nil {
				return nil, fmt.Errorf("postgres host %q resolved to an unparseable address", host)
			}
			if err := dialCheck(ip); err != nil {
				return nil, fmt.Errorf("postgres host %q resolved to %s: %w", host, ip, err)
			}
		}
		return addrs, nil
	}
	origDial := connCfg.DialFunc
	if origDial == nil {
		origDial = (&net.Dialer{}).DialContext
	}
	connCfg.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		if strings.HasPrefix(network, "unix") {
			return origDial(ctx, network, address)
		}
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, fmt.Errorf("postgres dial address %q: %w", address, err)
		}
		if ip := parseHostIP(host); ip != nil {
			if err := dialCheck(ip); err != nil {
				return nil, fmt.Errorf("postgres target %s: %w", ip, err)
			}
			return origDial(ctx, network, address)
		}
		// Defensive fallback if pgx passes an unresolved host directly to DialFunc.
		addrs, err := origLookup(ctx, host)
		if err != nil {
			return nil, err
		}
		if len(addrs) == 0 {
			return nil, fmt.Errorf("postgres host %q resolved to no addresses", host)
		}
		for _, addr := range addrs {
			ip := parseHostIP(addr)
			if ip == nil {
				return nil, fmt.Errorf("postgres host %q resolved to an unparseable address", host)
			}
			if err := dialCheck(ip); err != nil {
				return nil, fmt.Errorf("postgres host %q resolved to %s: %w", host, ip, err)
			}
		}
		var lastErr error
		for _, addr := range addrs {
			conn, err := origDial(ctx, network, net.JoinHostPort(addr, port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		return nil, lastErr
	}
	return stdlib.OpenDB(*connCfg), nil
}

func parseHostIP(raw string) net.IP {
	text := strings.TrimSpace(raw)
	if h, _, err := net.SplitHostPort(text); err == nil {
		text = h
	}
	text = strings.Trim(text, "[]")
	if i := strings.LastIndex(text, "%"); i >= 0 {
		text = text[:i]
	}
	return net.ParseIP(text)
}
