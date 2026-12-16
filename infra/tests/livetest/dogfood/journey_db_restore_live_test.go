// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// Database restore: the customer puts its PostgreSQL database back as it was at a past
// second, from the console (getloopscale/loop-runtime#271). The journey writes a row,
// takes a moment after it, writes a second row, asks for a restore to that moment and
// follows it until it succeeds. The database then has the first row and not the second,
// under the same name and with the same password; while the restore ran, the database
// could not be deleted.
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=db-restore
// LIVE pre-conditions: loopdatabases runs with LOOPDATABASES_RESTORE_NAMESPACE, the platform
// operator runs restores (databaseRestore.enabled), the tenant cluster has a completed
// backup, and LOOP_RUNTIME_DOGFOOD_DB_ACCESS says how the suite reaches the database
// (database_access.go).

package dogfood

import (
	"context"
	"fmt"
	"net"
	"os"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// restoreDeadline bounds one restore: the operator's Job times out at 20 minutes.
const restoreDeadline = 20 * time.Minute

var _ = Describe("Database restore", Label("live", "dogfood", "db-restore"), Ordered, func() {
	var (
		ctx       context.Context
		cancel    context.CancelFunc
		browser   *Browser
		databases string
		id        string
		host      string
		port      int
		database  string
		user      string
		password  string
		created   bool
		target    time.Time
		restoreID string
	)

	connect := func() (*pgx.Conn, error) {
		cfg, err := pgx.ParseConfig(fmt.Sprintf("postgres://%s@%s/%s?sslmode=verify-full&connect_timeout=10",
			user, net.JoinHostPort(host, strconv.Itoa(port)), database))
		if err != nil {
			return nil, err
		}
		cfg.Password = password
		return ConnectDatabase(ctx, os.Getenv(DatabaseAccessEnv), cfg)
	}

	describe := func(db map[string]any) {
		Expect(db).ToNot(BeNil(), "no database in the answer")
		id, _ = db["id"].(string)
		host, _ = db["host"].(string)
		p, _ := db["port"].(float64)
		port = int(p)
		database, _ = db["database"].(string)
		user, _ = db["user"].(string)
	}

	restoreState := func() map[string]any {
		res, err := browser.Do(ctx, "GET", databases+"/"+id+"/restores/"+restoreID, "application/json", nil, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Status).To(Equal(200), "reading the restore: %s", string(res.Body))
		r, _ := res.JSON()["restore"].(map[string]any)
		Expect(r).ToNot(BeNil(), "no restore in the answer: %s", string(res.Body))
		return r
	}

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), restoreDeadline+5*time.Minute)
		env := DefaultEnv()
		databases = env.AppBaseURL + "/v1/dashboard/databases"
		session, err := LoadSession()
		Expect(err).ToNot(HaveOccurred())
		browser, err = NewBrowser(env, session)
		Expect(err).ToNot(HaveOccurred())

		// A workspace holds one database; an existing one is taken over with a new password.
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
		password, _ = res.JSON()["password"].(string)
		Expect(password).ToNot(BeEmpty(), "the answer carries no password")
	})

	AfterAll(func() {
		defer cancel()
		if created && id != "" {
			res, err := browser.Do(ctx, "DELETE", databases+"/"+id, "application/json", nil, false)
			Expect(err).ToNot(HaveOccurred())
			Expect(res.Status).To(Equal(204), "deleting the journey's database: %s", string(res.Body))
		}
	})

	It("reaches back to a completed backup", func() {
		res, err := browser.Do(ctx, "GET", databases+"/"+id+"/restore-window", "application/json", nil, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Status).To(Equal(200), "reading the restore window: %s", string(res.Body))
		Expect(res.JSON()["earliest"]).ToNot(BeNil(), "the tenant cluster has no completed backup, so nothing can be restored")
	})

	It("writes a row before the target time and one after it", func() {
		conn, err := connect()
		Expect(err).ToNot(HaveOccurred(), "connecting to %s as %s", host, user)
		defer conn.Close(ctx)
		_, err = conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS restore_journey (label text PRIMARY KEY)`)
		Expect(err).ToNot(HaveOccurred())
		_, err = conn.Exec(ctx, `DELETE FROM restore_journey`)
		Expect(err).ToNot(HaveOccurred())
		_, err = conn.Exec(ctx, `INSERT INTO restore_journey VALUES ('before')`)
		Expect(err).ToNot(HaveOccurred())

		// Restores go to the second. The target is the server's clock a full second after the
		// first commit, and the second row is written a full second after the target, so
		// neither row sits on the boundary.
		var now time.Time
		Expect(conn.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now)).To(Succeed())
		target = now.Truncate(time.Second).Add(2 * time.Second)
		time.Sleep(time.Until(target.Add(time.Second)) + time.Second)
		_, err = conn.Exec(ctx, `INSERT INTO restore_journey VALUES ('after')`)
		Expect(err).ToNot(HaveOccurred())
	})

	It("starts a restore to the target time", func() {
		res, err := browser.Do(ctx, "POST", databases+"/"+id+"/restores", "application/json",
			map[string]any{"target_time": target.UTC().Format(time.RFC3339)}, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Status).To(Equal(202), "asking for the restore: %s", string(res.Body))
		r, _ := res.JSON()["restore"].(map[string]any)
		restoreID, _ = r["id"].(string)
		Expect(restoreID).ToNot(BeEmpty(), "the answer names no restore: %s", string(res.Body))
	})

	It("refuses to delete the database while the restore runs", func() {
		res, err := browser.Do(ctx, "DELETE", databases+"/"+id, "application/json", nil, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Status).To(Equal(409), "deleting during a restore: %s", string(res.Body))
	})

	It("finishes the restore", func() {
		deadline := time.Now().Add(restoreDeadline)
		var r map[string]any
		for {
			r = restoreState()
			if s := r["status"]; s == "succeeded" || s == "failed" || time.Now().After(deadline) {
				break
			}
			time.Sleep(10 * time.Second)
		}
		Expect(r["status"]).To(Equal("succeeded"), "restore %s: %v", restoreID, r)
	})

	It("has the row from before the target and not the one after, with the same password", func() {
		conn, err := connect()
		Expect(err).ToNot(HaveOccurred(), "the password from before the restore does not connect")
		defer conn.Close(ctx)
		var current string
		Expect(conn.QueryRow(ctx, `SELECT current_database()`).Scan(&current)).To(Succeed())
		Expect(current).To(Equal(database))
		rows, err := conn.Query(ctx, `SELECT label FROM restore_journey ORDER BY label`)
		Expect(err).ToNot(HaveOccurred())
		labels, err := pgx.CollectRows(rows, pgx.RowTo[string])
		Expect(err).ToNot(HaveOccurred())
		Expect(labels).To(Equal([]string{"before"}))
	})
})
