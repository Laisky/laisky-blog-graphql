// Command upload-metadata-migration prepares, verifies and seals a frozen
// legacy upload_files snapshot. It never mutates MongoDB.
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
	case "prepare":
	case "verify", importOperation:
		if *database == "" || *database == "admin" || *database == "local" || *database == "config" {
			return errors.New("valid source database required")
		}
	default:
		return errors.New("unknown migration operation")
	}
	var deadline time.Time
	if args[0] == importOperation {
		var e error
		deadline, e = time.Parse(time.RFC3339, *freeze)
		now := time.Now()
		if e != nil || !deadline.After(now) || deadline.Sub(now) > 2*time.Hour {
			return errors.New("valid bounded writer freeze required")
		}
	}
	store, e := dao.OpenPostgresUploadMetadata(ctx, os.Getenv("GQ_UPLOAD_METADATA_MIGRATION_PG_DSN"))
	if e != nil {
		return e
	}
	defer store.Close()
	if args[0] == "prepare" {
		return store.PrepareSchema(ctx)
	}
	uri := os.Getenv("GQ_UPLOAD_METADATA_MIGRATION_MONGO_URI")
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
	col := cli.Database(*database).Collection("upload_files")
	if args[0] == importOperation {
		snap, e := dao.ImportUploadMetadata(ctx, col, store, deadline)
		if e != nil {
			return e
		}
		fmt.Printf("verified %d receipts SHA256=%x\n", snap.Count, snap.SHA256)
		return nil
	}
	source, target, e := dao.VerifyUploadMetadata(ctx, col, store)
	fmt.Printf("source=%d SHA256=%x target=%d SHA256=%x\n", source.Count, source.SHA256, target.Count, target.SHA256)
	return e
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
