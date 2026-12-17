// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// Database size cap: a customer database is filled past its plan's cap, for real, and the
// workspace hears about it through its webhooks (getloopscale/loop-databases#18). The team is
// on Starter, whose cap is the smallest:
//   - at 80% of the cap, a database.size_warning delivery;
//   - at the cap, the database turns read only: a write fails with SQLSTATE 25006,
//     SHOW loopscale.read_only_reason names the cap, and a database.read_only delivery;
//   - the customer turns read only off in its session, as it may to delete data, and writes on
//     past 110% of the cap and a tenth of the cap more than it held when it turned read only:
//     the database is locked, no login works, and a database.blocked delivery.
//
// It writes about 0.7 GB, so it runs in the nightly run after the rebuild
// (infra/validate/validate.sh, VALIDATE_NIGHTLY), never after every deploy; the size-cap-wiring
// journey checks the wiring after each deploy. The receiver is the probe app of the journey's
// own project, as in the webhooks journey.
//
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=db-size-cap
// LIVE pre-conditions: the identity's team is on Starter (the nightly run's plan), loopdatabases
// runs with LOOPDATABASES_PLATFORM_API_URL, and LOOP_RUNTIME_DOGFOOD_DB_ACCESS says how the suite
// reaches the database (database_access.go).
package dogfood

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	sizeCapProject = "size-cap-nightly"
	// sizeCapBudget bounds the journey inside the group's 30 minute test timeout.
	sizeCapBudget = 28 * time.Minute
	// sizeCapReaction covers a sweep (every minute), a plan limits answer cached for a minute,
	// and the console's enqueuer and worker.
	sizeCapReaction = 5 * time.Minute
	// fillBatchRows rows of about 1.3 kB each, under the TOAST threshold so nothing is
	// compressed: about 30 MB on disk per batch.
	fillBatchRows = 20000
	// fillMargin is written past each threshold, so a size measured a little low still
	// crosses it.
	fillMargin = 16 << 20
)

var _ = Describe("Database size cap", Label("live", "dogfood", "db-size-cap"), Ordered, func() {
	var (
		ctx        context.Context
		cancel     context.CancelFunc
		env        Env
		engine     *Engine
		owner      *Browser
		target     ProbeTarget
		created    bool
		appURL     string
		webhookID  string
		databases  string
		id         string
		host       string
		port       int
		database   string
		user       string
		password   string
		capBytes   int64
		readOnlyAt int64
	)

	connect := func(ctx context.Context) (*pgx.Conn, error) {
		cfg, err := pgx.ParseConfig(fmt.Sprintf("postgres://%s@%s/%s?sslmode=verify-full&connect_timeout=10",
			user, net.JoinHostPort(host, strconv.Itoa(port)), database))
		if err != nil {
			return nil, err
		}
		cfg.Password = password
		return ConnectDatabase(ctx, os.Getenv(DatabaseAccessEnv), cfg)
	}

	// sizeCap reads the database's size_cap as the API shows it.
	sizeCap := func(ctx context.Context) (map[string]any, error) {
		res, err := owner.Do(ctx, http.MethodGet, databases+"/"+id, "application/json", nil, false)
		if err != nil {
			return nil, err
		}
		if res.Status != http.StatusOK {
			return nil, fmt.Errorf("GET the database answered %d: %s", res.Status, truncate(string(res.Body), 300))
		}
		db, _ := res.JSON()["database"].(map[string]any)
		sc, _ := db["size_cap"].(map[string]any)
		if sc == nil {
			return nil, fmt.Errorf("the database has no size_cap: %s", truncate(string(res.Body), 300))
		}
		return sc, nil
	}

	// fill writes until the database holds at least want bytes, and answers its size.
	fill := func(conn *pgx.Conn, want int64) int64 {
		GinkgoHelper()
		_, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS size_cap_fill (data text)`)
		Expect(err).ToNot(HaveOccurred())
		for {
			var size int64
			Expect(conn.QueryRow(ctx, `SELECT pg_database_size(current_database())`).Scan(&size)).To(Succeed())
			if size >= want {
				return size
			}
			_, err := conn.Exec(ctx, `INSERT INTO size_cap_fill (data)
				SELECT (SELECT string_agg(md5(random()::text || g::text || i::text), '') FROM generate_series(1, 40) i)
				FROM generate_series(1, $1) g`, fillBatchRows)
			Expect(err).ToNot(HaveOccurred(), "filling the database to %d bytes, at %d", want, size)
		}
	}

	// delivered waits for a delivery of event to the journey's webhook that the receiver
	// answered 200, and fails when the event was delivered more than once.
	delivered := func(event string) {
		GinkgoHelper()
		var copies int
		Expect(WaitFor(ctx, "a "+event+" delivery the receiver answered 200", sizeCapReaction, 10*time.Second, func(ctx context.Context) (bool, string) {
			res, err := owner.Do(ctx, http.MethodGet, env.AppBaseURL+"/v1/settings/webhooks/"+webhookID+"/deliveries", "application/json", nil, false)
			if err != nil {
				return false, err.Error()
			}
			if res.Status != http.StatusOK {
				return false, fmt.Sprintf("GET deliveries answered %d", res.Status)
			}
			var page struct {
				Deliveries []webhookDelivery `json:"deliveries"`
			}
			if err := json.Unmarshal(res.Body, &page); err != nil {
				return false, err.Error()
			}
			state := "no " + event + " delivery yet"
			copies = 0
			ok := false
			for _, d := range page.Deliveries {
				if d.EventType != event {
					continue
				}
				copies++
				if d.Status == "delivered" && d.LastResponseStatus != nil && *d.LastResponseStatus == http.StatusOK {
					ok = true
				}
				state = "delivery " + d.ID + " is " + d.Status
			}
			return ok, state
		})).To(Succeed())
		Expect(copies).To(Equal(1), "%s was delivered %d times in one episode", event, copies)
	}

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), sizeCapBudget)
		env = DefaultEnv()
		Expect(HealthcheckCloud(ctx, env)).To(Succeed())
		jwt, err := LoadJWT(env)
		Expect(err).ToNot(HaveOccurred())
		engine = NewEngine(env, jwt)
		session, err := LoadSession()
		Expect(err).ToNot(HaveOccurred())
		owner, err = NewBrowser(env, session)
		Expect(err).ToNot(HaveOccurred())
		databases = env.AppBaseURL + "/v1/dashboard/databases"
	})

	AfterAll(func() {
		// A context of its own: the journey's may be spent, and a failed run still removes
		// what it created, the 0.7 GB database first.
		cleanup, stop := context.WithTimeout(context.Background(), 2*time.Minute)
		defer stop()
		if id != "" {
			if res, err := owner.Do(cleanup, http.MethodDelete, databases+"/"+id, "application/json", nil, false); err != nil || res.Status != http.StatusNoContent {
				GinkgoWriter.Printf("cleanup: could not delete the database %s: %v %v\n", id, err, res.Status)
			}
		}
		if webhookID != "" {
			_, _ = owner.Do(cleanup, http.MethodDelete, env.AppBaseURL+"/v1/settings/webhooks/"+webhookID, "application/json", nil, false)
		}
		if created {
			if err := engine.json(cleanup, http.MethodDelete, "/api/v1/projects/"+url.PathEscape(target.Name), idempotencyKey(), nil, nil); err != nil {
				GinkgoWriter.Printf("cleanup: could not delete the project %s: %v\n", target.Name, err)
			}
		}
		cancel()
	})

	It("deploys the receiver and registers a webhook for the size events", func() {
		var err error
		target, err = engine.EnsureProject(ctx, sizeCapProject)
		Expect(err).ToNot(HaveOccurred(), "create the project %s", sizeCapProject)
		Expect(target.Reused).To(BeFalse(), "the plan refused the project %s; the journey deploys only to its own", sizeCapProject)
		created = true
		manifest, err := ProbeAppManifest(target.Name)
		Expect(err).ToNot(HaveOccurred())
		bundle, err := ProbeAppBundle(target.Name)
		Expect(err).ToNot(HaveOccurred())
		sourceID, err := engine.UploadSource(ctx, manifest, bundle)
		Expect(err).ToNot(HaveOccurred(), "upload the source")
		buildID, err := engine.SubmitBuild(ctx, map[string]any{
			"project_id": target.Name, "environment": ProbeEnvironment, "commit_sha": sourceID,
			"apps": []map[string]any{{"name": ProbeApp, "type": "server", "runtime": "node", "port": ProbePort, "start": "node server.js"}},
		})
		Expect(err).ToNot(HaveOccurred(), "submit the build")
		Expect(WaitFor(ctx, "the receiver's release is active and answers", buildTimeout+releaseTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			build, err := engine.GetBuild(ctx, buildID)
			if err != nil {
				return false, err.Error()
			}
			if BuildOutcome(build.Status) == "failed" {
				Fail(fmt.Sprintf("build %s ended %s: %s", buildID, build.Status, build.Error))
			}
			status, err := engine.Status(ctx, target.Name, ProbeEnvironment)
			if err != nil {
				return false, err.Error()
			}
			if status.ActiveRelease == nil || status.ActiveRelease.BuildID != buildID || status.URL == "" {
				return false, "build " + build.Status + ", sync " + status.SyncStatus
			}
			code, err := CallApp(ctx, env.HTTPClient, status.URL, "/health")
			if err != nil {
				return false, err.Error()
			}
			appURL = status.URL
			return code == http.StatusOK, fmt.Sprintf("GET /health answered %d", code)
		})).To(Succeed())

		res, err := owner.Do(ctx, http.MethodPost, env.AppBaseURL+"/v1/settings/webhooks", "application/json", map[string]any{
			"url": strings.TrimRight(appURL, "/") + "/hook?marker=size-cap-" + randomToken(8), "label": "staging nightly size cap",
			"events": []string{"database.size_warning", "database.read_only", "database.blocked"},
		}, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Status).To(Equal(http.StatusOK), "POST /v1/settings/webhooks: %s", truncate(string(res.Body), 300))
		webhookID, _ = res.JSON()["id"].(string)
		Expect(webhookID).ToNot(BeEmpty())
	})

	It("creates a database and reads its plan's cap", func() {
		res, err := owner.Do(ctx, http.MethodPost, databases, "application/json", map[string]any{}, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Status).To(Equal(http.StatusCreated), "creating the journey's database: %s", truncate(string(res.Body), 300))
		db, _ := res.JSON()["database"].(map[string]any)
		Expect(db).ToNot(BeNil(), "no database in the answer")
		id, _ = db["id"].(string)
		host, _ = db["host"].(string)
		p, _ := db["port"].(float64)
		port = int(p)
		database, _ = db["database"].(string)
		user, _ = db["user"].(string)
		password, _ = res.JSON()["password"].(string)
		Expect(password).ToNot(BeEmpty(), "the answer carries no password")

		Expect(WaitFor(ctx, "the first check of the database's size", sizeCapReaction, 10*time.Second, func(ctx context.Context) (bool, string) {
			sc, err := sizeCap(ctx)
			if err != nil {
				return false, err.Error()
			}
			c, _ := sc["cap_bytes"].(float64)
			capBytes = int64(c)
			return capBytes > 0 && sc["plan"] == "starter", fmt.Sprintf("size_cap %v", sc)
		})).To(Succeed())
	})

	It("warns the workspace at 80% of the cap", func() {
		conn, err := connect(ctx)
		Expect(err).ToNot(HaveOccurred(), "connecting to %s as %s", host, user)
		defer conn.Close(ctx)
		fill(conn, capBytes*8/10+fillMargin)
		delivered("database.size_warning")
	})

	It("turns the database read only at the cap and says why", func() {
		conn, err := connect(ctx)
		Expect(err).ToNot(HaveOccurred())
		readOnlyAt = fill(conn, capBytes+fillMargin)
		_ = conn.Close(ctx)

		var reason string
		Expect(WaitFor(ctx, "a write fails with SQLSTATE 25006", sizeCapReaction, 10*time.Second, func(ctx context.Context) (bool, string) {
			conn, err := connect(ctx)
			if err != nil {
				return false, err.Error()
			}
			defer conn.Close(ctx)
			_, err = conn.Exec(ctx, `INSERT INTO size_cap_fill (data) VALUES ('one more row')`)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "25006" {
				return false, fmt.Sprintf("the write answered %v", err)
			}
			Expect(conn.QueryRow(ctx, `SHOW loopscale.read_only_reason`).Scan(&reason)).To(Succeed())
			return true, ""
		})).To(Succeed())
		Expect(reason).To(ContainSubstring("starter"), "SHOW loopscale.read_only_reason does not name the plan")
		delivered("database.read_only")
	})

	It("locks the database once it grew on past 110% of the cap", func() {
		conn, err := connect(ctx)
		Expect(err).ToNot(HaveOccurred())
		_, err = conn.Exec(ctx, `SET default_transaction_read_only = off`)
		Expect(err).ToNot(HaveOccurred(), "turning read only off in the session, as a customer deleting data does")
		fill(conn, max(capBytes*11/10, readOnlyAt+capBytes/10)+fillMargin)
		_ = conn.Close(ctx)

		Expect(WaitFor(ctx, "no login works on the locked database", sizeCapReaction, 10*time.Second, func(ctx context.Context) (bool, string) {
			conn, err := connect(ctx)
			if err == nil {
				_ = conn.Close(ctx)
				return false, "the login still works"
			}
			return true, ""
		})).To(Succeed())
		sc, err := sizeCap(ctx)
		Expect(err).ToNot(HaveOccurred())
		Expect(sc["state"]).To(Equal("locked"), "size_cap %v", sc)
		delivered("database.blocked")
	})
})
