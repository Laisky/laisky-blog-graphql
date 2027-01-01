// Command monitor-migration verifies and seals frozen monitor domain collections.
// It never mutates MongoDB or reads ask-user tokens.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Laisky/errors/v2"

	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"

	"github.com/Laisky/laisky-blog-graphql/internal/web/telegram/dao"
)

const importOperation = "import"
const prepareOperation = "prepare"

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("specify prepare, verify or import")
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	database := fs.String("source-db", "", "explicit Mongo source database")
	freeze := fs.String("quiesced-until", "", "RFC3339 independently verified writer freeze deadline")
	if e := fs.Parse(args[1:]); e != nil || fs.NArg() != 0 {
		return errors.New("invalid migration arguments")
	}
	switch args[0] {
	case prepareOperation:
	case "verify", importOperation:
		if *database == "" || *database == "admin" || *database == "local" || *database == "config" {
			return errors.New("valid source database required")
		}
	default:
		return errors.New("unknown migration operation")
	}
	var deadline time.Time
	if args[0] != prepareOperation {
		var e error
		deadline, e = time.Parse(time.RFC3339, *freeze)
		now := time.Now()
		if e != nil || !deadline.After(now) || deadline.Sub(now) > 2*time.Hour {
			return errors.New("valid bounded writer freeze required")
		}
	}
	store, e := dao.OpenPostgresMonitor(ctx, os.Getenv("GQ_MONITOR_MIGRATION_PG_DSN"))
	if e != nil {
		return e
	}
	defer store.Close()
	if args[0] == prepareOperation {
		return store.PrepareSchema(ctx)
	}
	uri := os.Getenv("GQ_MONITOR_MIGRATION_MONGO_URI")
	if uri == "" {
		return errors.New("Mongo migration settings missing")
	}
	cli, e := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if e != nil {
		return errors.New("connect migration Mongo failed")
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = cli.Disconnect(closeCtx)
	}()
	snap, e := store.Reconcile(ctx, cli.Database(*database), deadline, args[0] == importOperation)
	if e != nil {
		return e
	}
	fmt.Printf("verified %d monitor records SHA256=%x\n", snap.Count, snap.SHA256)
	return nil
}
func main() {
	root, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(root, 2*time.Hour)
	defer cancel()
	if e := run(ctx, os.Args[1:]); e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}
