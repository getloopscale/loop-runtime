// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// Database entry: a customer's PostgreSQL database reached from outside the platform
// (getloopscale/loop-runtime#271). The journey takes the workspace's database from the
// console, connects to the host the console hands out with sslmode=verify-full, as a
// customer's application would, and checks what the entry must refuse: a client without
// TLS, the template every customer database is copied from, and a password that was
// rotated away. Through the database proxy in front of the pooler (getloopscale/loop-databases#5)
// it also checks that the database's network access holds: an address outside the allowed
// sources, a blocked database and a host that names another database are refused. A second
// tenant, the peer identity validate.sh seeds, gets a database of its own, and each tenant's
// credential is refused on the other's database.
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=db-entry
// LIVE pre-conditions: loopdatabases and its proxy run, and `task staging:db-entry` has the
// host's HAProxy send the 5432 to the proxy with a PROXY v2 header (infra/staging/edge/db-entry.sh).

package dogfood

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Database entry", Label("live", "dogfood", "db-entry"), Ordered, func() {
	var (
		ctx      context.Context
		cancel   context.CancelFunc
		env      Env
		browser  *Browser
		id       string
		host     string
		port     int
		database string
		user     string
		password string
		created  bool
		// databases is the console's route to loopdatabases.
		databases string
	)

	// connect opens a session as a customer's application would. The password goes in the
	// config, never in the connection string, so no error message can carry it.
	connectTo := func(h string, p int, db, u, pw string) (*pgx.Conn, error) {
		cfg, err := pgx.ParseConfig(fmt.Sprintf("postgres://%s@%s/%s?sslmode=verify-full&connect_timeout=10",
			u, net.JoinHostPort(h, strconv.Itoa(p)), db))
		if err != nil {
			return nil, err
		}
		cfg.Password = pw
		return pgx.ConnectConfig(ctx, cfg)
	}
	connect := func(db, pw, sslmode string) (*pgx.Conn, error) {
		cfg, err := pgx.ParseConfig(fmt.Sprintf("postgres://%s@%s/%s?sslmode=%s&connect_timeout=10",
			user, net.JoinHostPort(host, strconv.Itoa(port)), db, sslmode))
		if err != nil {
			return nil, err
		}
		cfg.Password = pw
		return pgx.ConnectConfig(ctx, cfg)
	}

	// connectAs is connect with another TLS server name: the name a client puts in the
	// handshake, while it dials the same address.
	connectAs := func(serverName string) (*pgx.Conn, error) {
		cfg, err := pgx.ParseConfig(fmt.Sprintf("postgres://%s@%s/%s?sslmode=verify-full&connect_timeout=10",
			user, net.JoinHostPort(host, strconv.Itoa(port)), database))
		if err != nil {
			return nil, err
		}
		cfg.Password = password
		cfg.TLSConfig.ServerName = serverName
		return pgx.ConnectConfig(ctx, cfg)
	}

	// network sets who may connect, through the console as the team's owner would.
	network := func(sources []string, publicConnections string) {
		res, err := browser.Do(ctx, "PATCH", databases+"/"+id+"/network", "application/json",
			map[string]any{"allowed_sources": sources, "public_connections": publicConnections}, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Status).To(Equal(200), "changing the network access: %s", string(res.Body))
	}

	// refusedBefore asserts the proxy refused the connection itself, with 28000 and a reason,
	// so the refusal is the rule and not a password or a timeout.
	refusedBefore := func(conn *pgx.Conn, err error, reason string) error {
		if conn != nil {
			_ = conn.Close(ctx)
			return fmt.Errorf("the connection was accepted")
		}
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) {
			return fmt.Errorf("no PostgreSQL error: %v", err)
		}
		if pgErr.Code != "28000" || !strings.Contains(pgErr.Message, reason) {
			return fmt.Errorf("refused with %s %q, want 28000 with %q", pgErr.Code, pgErr.Message, reason)
		}
		return nil
	}

	// describe reads the connection fields of a database as the API shows it (list, get,
	// create). The password is never among them.
	describe := func(db map[string]any) {
		Expect(db).ToNot(BeNil(), "no database in the answer")
		id, _ = db["id"].(string)
		host, _ = db["host"].(string)
		p, _ := db["port"].(float64)
		port = int(p)
		database, _ = db["database"].(string)
		user, _ = db["user"].(string)
	}
	// secret reads the password of a create or rotate answer, the one time it is shown.
	secret := func(body map[string]any) {
		password, _ = body["password"].(string)
		Expect(password).ToNot(BeEmpty(), "the answer carries no password")
	}

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 8*time.Minute) // 3 minutes, the 70 idle seconds of the session bounds step and the peer tenant's database
		env = DefaultEnv()
		databases = env.AppBaseURL + "/v1/dashboard/databases"
		session, err := LoadSession()
		Expect(err).ToNot(HaveOccurred())
		browser, err = NewBrowser(env, session)
		Expect(err).ToNot(HaveOccurred())

		// A workspace holds one database. When the team already has one, the journey
		// takes it over with a new password and leaves it in place.
		res, err := browser.Do(ctx, "GET", databases, "application/json", nil, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Status).To(Equal(200), "listing the databases: %s", string(res.Body))
		existing, _ := res.JSON()["databases"].([]any)
		if len(existing) > 0 {
			first, _ := existing[0].(map[string]any)
			describe(first)
			res, err = browser.Do(ctx, "POST", databases+"/"+id+"/password", "application/json", map[string]any{}, false)
			Expect(err).ToNot(HaveOccurred())
			Expect(res.Status).To(Equal(200), "rotating the existing database's password: %s", string(res.Body))
		} else {
			res, err = browser.Do(ctx, "POST", databases, "application/json", map[string]any{}, false)
			Expect(err).ToNot(HaveOccurred())
			Expect(res.Status).To(Equal(201), "creating the journey's database: %s", string(res.Body))
			created = true
			db, _ := res.JSON()["database"].(map[string]any)
			describe(db)
		}
		secret(res.JSON())
	})

	AfterAll(func() {
		defer cancel()
		if created && id != "" {
			res, err := browser.Do(ctx, "DELETE", databases+"/"+id, "application/json", nil, false)
			Expect(err).ToNot(HaveOccurred())
			Expect(res.Status).To(Equal(204), "deleting the journey's database: %s", string(res.Body))
		}
	})

	It("hands out a public host, not a name inside the cluster", func() {
		Expect(host).ToNot(HaveSuffix(".svc.cluster.local"))
		addrs, err := net.DefaultResolver.LookupHost(ctx, host)
		Expect(err).ToNot(HaveOccurred(), "%s does not resolve", host)
		Expect(addrs).ToNot(BeEmpty())
	})

	// The host names this database, not the cluster: <id>.<shared host> (#352). A string
	// that names one database lets the edge tell databases apart and survives a move of
	// the database to another cluster.
	It("hands out a host of the database's own", func() {
		Expect(id).To(HavePrefix("db_"))
		Expect(host).To(HavePrefix(strings.TrimPrefix(id, "db_")+"."), "the host %s does not name database %s", host, id)
	})

	It("connects with sslmode=verify-full and the session is encrypted", func() {
		conn, err := connect(database, password, "verify-full")
		Expect(err).ToNot(HaveOccurred(), "connecting to %s as %s", host, user)
		defer conn.Close(ctx)
		// The client's leg: the connection pgx holds is a TLS one, checked against the name.
		_, encrypted := conn.PgConn().Conn().(*tls.Conn)
		Expect(encrypted).To(BeTrue(), "the client's connection to %s is not TLS", host)
		// PgBouncer's leg to PostgreSQL, as the server reports it.
		var current string
		var ssl bool
		Expect(conn.QueryRow(ctx,
			"SELECT current_database(), (SELECT ssl FROM pg_stat_ssl WHERE pid = pg_backend_pid())",
		).Scan(&current, &ssl)).To(Succeed())
		Expect(current).To(Equal(database))
		Expect(ssl).To(BeTrue(), "PgBouncer reached PostgreSQL without TLS")
	})

	// The bounds a customer's session cannot lift (getloopscale/loop-runtime#680): the server
	// caps temporary files with temp_file_limit, which only a superuser may change, and
	// PgBouncer ends a transaction left idle past idle_transaction_timeout (60 s) whatever the
	// session SETs. Its query_timeout (300 s) is read from the same Pooler and is not waited
	// out here.
	It("bounds a customer's session where the customer cannot lift the bound", func() {
		conn, err := connect(database, password, "verify-full")
		Expect(err).ToNot(HaveOccurred(), "connecting to %s as %s", host, user)
		defer func() { _ = conn.Close(context.Background()) }()

		var tempFileLimit string
		Expect(conn.QueryRow(ctx, "SHOW temp_file_limit").Scan(&tempFileLimit)).To(Succeed())
		Expect(tempFileLimit).To(Equal("1GB"), "temp_file_limit on the tenant cluster")
		_, err = conn.Exec(ctx, "SET temp_file_limit = -1")
		Expect(err).To(HaveOccurred(), "the customer's role lifted temp_file_limit")

		_, err = conn.Exec(ctx, "BEGIN")
		Expect(err).ToNot(HaveOccurred())
		// PgBouncer closes the client's connection itself once the bound passes, so the journey
		// waits on the socket for that close instead of sleeping past the bound: it ends a
		// second or so after 60 s, and says when the close came.
		By("an open transaction left idle until PgBouncer ends it, 70 seconds at most")
		idleSince := time.Now()
		waitCtx, stopWait := context.WithTimeout(ctx, 70*time.Second)
		closed := conn.PgConn().WaitForNotification(waitCtx)
		stopWait()
		idle := time.Since(idleSince)
		Expect(closed).To(HaveOccurred(), "the connection gave a notification instead of ending the idle transaction")
		Expect(waitCtx.Err()).ToNot(HaveOccurred(), "a transaction idle for 70 seconds was still open; PgBouncer's idle_transaction_timeout is 60")
		Expect(idle).To(BeNumerically(">=", 55*time.Second),
			"the idle transaction ended after %s, before the 60 s bound: something other than idle_transaction_timeout closed it: %v", idle, closed)
		_, err = conn.Exec(ctx, "SELECT 1")
		Expect(err).To(HaveOccurred(), "the session went on after PgBouncer ended its idle transaction")
		By(fmt.Sprintf("after %s idle in a transaction: %v", idle.Round(time.Second), closed))
	})

	It("refuses a client without TLS", func() {
		conn, err := connect(database, password, "disable")
		if conn != nil {
			_ = conn.Close(ctx)
		}
		Expect(err).To(HaveOccurred(), "a plaintext connection to %s was accepted", host)
		// Refused by the server, with a PostgreSQL error, not by the 10-second connect
		// timeout: the client used to wait 60 s for an HTTP 400 from Traefik (#332).
		var pgErr *pgconn.PgError
		Expect(errors.As(err, &pgErr)).To(BeTrue(),
			"a plaintext client to %s got no PostgreSQL error from the server: %v", host, err)
	})

	It("refuses the customer's role on the template database", func() {
		conn, err := connect("tenant_template", password, "verify-full")
		if conn != nil {
			_ = conn.Close(ctx)
		}
		Expect(err).To(HaveOccurred(), "the customer's role connected to tenant_template")
	})

	It("refuses the old password after a rotation and accepts the new one", func() {
		old := password
		res, err := browser.Do(ctx, "POST", databases+"/"+id+"/password", "application/json", map[string]any{}, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Status).To(Equal(200), "rotating the password: %s", string(res.Body))
		secret(res.JSON())
		Expect(password).ToNot(Equal(old))

		conn, err := connect(database, old, "verify-full")
		if conn != nil {
			_ = conn.Close(ctx)
		}
		Expect(err).To(HaveOccurred(), "the rotated-away password still connects")

		conn, err = connect(database, password, "verify-full")
		Expect(err).ToNot(HaveOccurred(), "the new password does not connect")
		_ = conn.Close(ctx)
	})

	// TEST-NET-1 (RFC 5737) is never a client's address, so a list holding only it admits no one.
	// The proxy caches a database's access for 5 seconds, hence Eventually.
	It("refuses an address outside the allowed sources and admits it again once the list is empty", func() {
		DeferCleanup(func() { network([]string{}, "allowed") })
		network([]string{"192.0.2.0/24"}, "allowed")
		Eventually(func() error {
			conn, err := connect(database, password, "verify-full")
			return refusedBefore(conn, err, "not in the allowed sources")
		}).WithTimeout(30 * time.Second).WithPolling(time.Second).Should(Succeed())

		network([]string{}, "allowed")
		Eventually(func() error {
			conn, err := connect(database, password, "verify-full")
			if err != nil {
				return err
			}
			return conn.Close(ctx)
		}).WithTimeout(30 * time.Second).WithPolling(time.Second).Should(Succeed())
	})

	It("refuses every public connection while they are blocked", func() {
		DeferCleanup(func() { network([]string{}, "allowed") })
		network([]string{}, "blocked")
		Eventually(func() error {
			conn, err := connect(database, password, "verify-full")
			return refusedBefore(conn, err, "public connections")
		}).WithTimeout(30 * time.Second).WithPolling(time.Second).Should(Succeed())
	})

	// The certificate covers every database's host, so a client could name another database's
	// host and ask for this database; the proxy holds the two to be the same.
	It("refuses a host that names another database", func() {
		shared := strings.TrimPrefix(host, strings.TrimPrefix(id, "db_")+".")
		conn, err := connectAs("0000000000." + shared)
		Expect(refusedBefore(conn, err, "not \""+database+"\"")).To(Succeed())
	})
	// Two tenants on one cluster: a role reaches its own database and no other, whichever
	// database's name the client puts in the handshake.
	Context("between tenants", Ordered, func() {
		var (
			peer                                                   *Browser
			peerID, peerHost, peerDatabase, peerUser, peerPassword string
			peerPort                                               int
			peerCreated                                            bool
		)

		// refusedTo asserts a session was refused with a PostgreSQL error of authentication or
		// permission, never accepted and never a network failure.
		refusedTo := func(conn *pgx.Conn, err error) error {
			if conn != nil {
				_ = conn.Close(ctx)
				return fmt.Errorf("the connection was accepted")
			}
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) {
				return fmt.Errorf("no PostgreSQL error: %v", err)
			}
			switch pgErr.Code {
			case "28000", "28P01", "42501":
				return nil
			}
			return fmt.Errorf("refused with %s %q, want an authentication or permission error", pgErr.Code, pgErr.Message)
		}

		BeforeAll(func() {
			path := os.Getenv("LOOP_RUNTIME_DOGFOOD_PEER_SESSION_PATH")
			Expect(path).ToNot(BeEmpty(), "LOOP_RUNTIME_DOGFOOD_PEER_SESSION_PATH is not set: validate.sh seeds the peer tenant")
			raw, err := os.ReadFile(path) //nolint:gosec // G304: the path comes from validate.sh
			Expect(err).ToNot(HaveOccurred())
			peer, err = NewBrowser(env, strings.TrimSpace(string(raw)))
			Expect(err).ToNot(HaveOccurred())
			// The first exchange gives a new identity its team.
			exchanged, err := peer.ExchangeSession(ctx, env)
			Expect(err).ToNot(HaveOccurred())
			Expect(exchanged.Status).To(Equal(200), "the peer's session was not exchanged: %s", string(exchanged.Body))

			res, err := peer.Do(ctx, "GET", databases, "application/json", nil, false)
			Expect(err).ToNot(HaveOccurred())
			Expect(res.Status).To(Equal(200), "listing the peer's databases: %s", string(res.Body))
			var db map[string]any
			if existing, _ := res.JSON()["databases"].([]any); len(existing) > 0 {
				db, _ = existing[0].(map[string]any)
				peerID, _ = db["id"].(string)
				res, err = peer.Do(ctx, "POST", databases+"/"+peerID+"/password", "application/json", map[string]any{}, false)
				Expect(err).ToNot(HaveOccurred())
				Expect(res.Status).To(Equal(200), "rotating the peer database's password: %s", string(res.Body))
			} else {
				res, err = peer.Do(ctx, "POST", databases, "application/json", map[string]any{}, false)
				Expect(err).ToNot(HaveOccurred())
				Expect(res.Status).To(Equal(201), "creating the peer's database: %s", string(res.Body))
				peerCreated = true
				db, _ = res.JSON()["database"].(map[string]any)
			}
			Expect(db).ToNot(BeNil(), "no database in the peer's answer")
			peerID, _ = db["id"].(string)
			peerHost, _ = db["host"].(string)
			p, _ := db["port"].(float64)
			peerPort = int(p)
			peerDatabase, _ = db["database"].(string)
			peerUser, _ = db["user"].(string)
			peerPassword, _ = res.JSON()["password"].(string)
			Expect(peerPassword).ToNot(BeEmpty(), "the peer's answer carries no password")
			Expect(peerDatabase).ToNot(Equal(database), "the two tenants share a database")

			// The peer's own credential works first, so a refusal below is the rule and not a
			// database that is not ready.
			Eventually(func() error {
				conn, err := connectTo(peerHost, peerPort, peerDatabase, peerUser, peerPassword)
				if err != nil {
					return err
				}
				return conn.Close(ctx)
			}).WithTimeout(90*time.Second).WithPolling(3*time.Second).Should(Succeed(), "the peer cannot open its own database")
		})

		AfterAll(func() {
			if peerCreated && peerID != "" {
				res, err := peer.Do(ctx, "DELETE", databases+"/"+peerID, "application/json", nil, false)
				Expect(err).ToNot(HaveOccurred())
				Expect(res.Status).To(Equal(204), "deleting the peer's database: %s", string(res.Body))
			}
		})

		It("refuses this tenant's credential on the other tenant's database", func() {
			conn, err := connectTo(peerHost, peerPort, peerDatabase, user, password)
			Expect(refusedTo(conn, err)).To(Succeed(), "%s on %s at %s", user, peerDatabase, peerHost)
		})

		It("refuses the other tenant's credential on this tenant's database", func() {
			conn, err := connectTo(host, port, database, peerUser, peerPassword)
			Expect(refusedTo(conn, err)).To(Succeed(), "%s on %s at %s", peerUser, database, host)
		})
	})
})
