package pageindex

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	errors "github.com/Laisky/errors/v2"

	"github.com/Laisky/laisky-blog-graphql/internal/mcp/files"
)

func (p *Plugin) publishPageIndex(ctx context.Context, sys files.PageIndexTransactionalFS, auth files.AuthContext,
	project, path string, tree *Tree, entry IndexEntry, summary files.PluginSummaryInput,
) error {
	// Tree building and serialization do not occupy the tenant lock.
	body, err := json.MarshalIndent(tree, "", "  ")
	if err != nil {
		return errors.Wrap(err, "encode pageindex tree")
	}
	return errors.WithStack(sys.UpdatePageIndex(ctx, p.userFS, auth, project, func(tx files.PageIndexTx) error {
		published, err := tx.PublishSummary(path, summary)
		if err != nil || !published {
			return errors.Wrap(err, "publish pageindex source summary")
		}
		ix, err := decodeIndex(tx.Read(indexPath()))
		if err != nil {
			return errors.WithStack(err)
		}
		ix[path] = entry
		if err := tx.Write(treePath(entry.DocID), body); err != nil {
			return errors.Wrap(err, "write pageindex tree")
		}
		return errors.WithStack(writePageIndexCatalog(tx, ix, p.now()))
	}))
}

func writePageIndexCatalog(tx files.PageIndexTx, ix Index, now time.Time) error {
	body, err := json.MarshalIndent(ix, "", "  ")
	if err != nil {
		return errors.Wrap(err, "encode pageindex catalog")
	}
	meta, err := json.MarshalIndent(Meta{UpdatedAt: now.UTC().Format(time.RFC3339Nano), Count: len(ix)}, "", "  ")
	if err != nil {
		return errors.Wrap(err, "encode pageindex metadata")
	}
	if err := tx.Write(indexPath(), body); err != nil {
		return errors.Wrap(err, "write pageindex catalog")
	}
	return errors.Wrap(tx.Write(metaPath(), meta), "write pageindex metadata")
}

func (p *Plugin) deletePageIndex(ctx context.Context, sys files.PageIndexTransactionalFS, auth files.AuthContext,
	project, path string, recursive bool,
) (files.DeleteResult, error) {
	var result files.DeleteResult
	err := sys.UpdatePageIndex(ctx, p.userFS, auth, project, func(tx files.PageIndexTx) error {
		deleted, candidates, err := tx.DeleteSource(path, recursive)
		if err != nil {
			return errors.WithStack(err)
		}
		ix, err := decodeIndex(tx.Read(indexPath()))
		if err != nil {
			return errors.WithStack(err)
		}
		removed, paths := pageIndexDeletion(ix, auth, project, path, recursive, candidates)
		if len(ix) == 0 {
			paths = append(paths, indexPath(), metaPath())
		} else if removed > 0 {
			if err := writePageIndexCatalog(tx, ix, p.now()); err != nil {
				return errors.WithStack(err)
			}
		}
		if err := tx.Delete(paths); err != nil {
			return errors.WithStack(err)
		}
		result.DeletedCount = deleted.DeletedCount
		if result.DeletedCount == 0 {
			result.DeletedCount = removed
		}
		return nil
	})
	if err != nil {
		return files.DeleteResult{}, errors.Wrap(err, "delete pageindex document")
	}
	if result.DeletedCount == 0 {
		// An idempotent cleanup can still remove old empty files or an
		// unpublished tree. Preserve the user-file API's missing-path result.
		return result, files.NewError(files.ErrCodeNotFound, "path not found", false)
	}
	return result, nil
}

func pageIndexDeletion(ix Index, auth files.AuthContext, project, target string, recursive bool, candidates []string) (int, []string) {
	prefix := strings.TrimSuffix(target, "/") + "/"
	dead := make(map[string]struct{}, len(candidates))
	for _, source := range candidates {
		if isLongDocPath(source) {
			dead[treePath(docIDFromAuth(auth, project, source))] = struct{}{}
		}
	}
	removed := 0
	for name, entry := range ix {
		if name == target || recursive && strings.HasPrefix(name, prefix) {
			if entry.DocID != "" && !strings.ContainsAny(entry.DocID, "/\\") {
				dead[treePath(entry.DocID)] = struct{}{}
			}
			delete(ix, name)
			removed++
		}
	}
	// A retained mapping is authoritative, including historical aliases.
	delete(dead, indexPath())
	delete(dead, metaPath())
	for _, entry := range ix {
		delete(dead, treePath(entry.DocID))
	}
	paths := make([]string, 0, len(dead)+2)
	for name := range dead {
		paths = append(paths, name)
	}
	slices.Sort(paths)
	return removed, paths
}
