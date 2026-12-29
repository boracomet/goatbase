package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"gobibase/internal/config"

	"github.com/jackc/pgx/v5"
)

// ImportFiles downloads the bytes of every row in storage.objects from another
// Supabase project. Files that are already here are skipped, so an interrupted
// run can be repeated.
func ImportFiles(ctx context.Context, cfg *config.Config, dsn, api, key string, out io.Writer) error {
	s := &Server{cfg: cfg}
	var err error
	if cfg.StorageBackend == "s3" {
		s.files, err = newS3Backend(cfg)
	} else {
		s.files, err = newFileBackend(cfg.StorageDir, cfg.StorageBucket)
	}
	if err != nil {
		return err
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	type obj struct {
		Bucket, Name, Version, Mime, Cache, Encoding string
		Size                                         int64
	}
	rows, err := conn.Query(ctx, `select bucket_id, name, coalesce(version, ''), coalesce(metadata->>'mimetype', ''), coalesce(metadata->>'cacheControl', ''),
		coalesce(metadata->>'contentEncoding', ''), coalesce((metadata->>'size')::bigint, -1) from storage.objects order by bucket_id, name`)
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[obj])
	if err != nil {
		return err
	}
	api = strings.TrimRight(api, "/")
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, ResponseHeaderTimeout: time.Minute, MaxIdleConnsPerHost: 8}}
	fetch := func(o obj) error {
		parts := strings.Split(o.Name, "/")
		for i, p := range parts {
			parts[i] = url.PathEscape(p)
		}
		req, err := http.NewRequestWithContext(ctx, "GET", api+"/storage/v1/object/authenticated/"+url.PathEscape(o.Bucket)+"/"+strings.Join(parts, "/"), nil)
		if err != nil {
			return err
		}
		req.Header.Set("apikey", key)
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Accept-Encoding", "identity") // the stored bytes
		res, err := client.Do(req)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			b, _ := io.ReadAll(io.LimitReader(res.Body, 300))
			return fmt.Errorf("%s: %s", res.Status, b)
		}
		c := s.contentOf(o.Bucket, o.Name, o.Version)
		m, err := s.files.put(ctx, c, res.Body, fileMeta{mime: o.Mime, cacheControl: o.Cache, encoding: o.Encoding, size: res.ContentLength})
		if err == nil && o.Size >= 0 && m.size != o.Size {
			s.files.remove(ctx, []content{c})
			err = fmt.Errorf("got %d of %d bytes", m.size, o.Size)
		}
		return err
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	var done, had, failed int
	var bytes int64
	next := make(chan obj)
	for range 8 {
		wg.Go(func() {
			for o := range next {
				if m, err := s.files.head(ctx, s.contentOf(o.Bucket, o.Name, o.Version)); err == nil && m.size == o.Size {
					mu.Lock()
					had++
					mu.Unlock()
					continue
				}
				var err error
				for try := range 3 {
					if err = fetch(o); err == nil || ctx.Err() != nil {
						break
					}
					time.Sleep(time.Duration(try) * time.Second)
				}
				mu.Lock()
				if err != nil {
					failed++
					fmt.Fprintf(out, "  %s/%s: %v\n", o.Bucket, o.Name, err)
				} else {
					done, bytes = done+1, bytes+max(o.Size, 0)
					if done%500 == 0 {
						fmt.Fprintf(out, "  %d of %d files\n", done+had, len(list))
					}
				}
				mu.Unlock()
			}
		})
	}
	for _, o := range list {
		if ctx.Err() != nil {
			break
		}
		next <- o
	}
	close(next)
	wg.Wait()
	fmt.Fprintf(out, "Files: %d copied (%.1f MB), %d were already here, %d failed\n", done, float64(bytes)/1e6, had, failed)
	if failed > 0 || ctx.Err() != nil {
		return errors.New("not all files were copied; run the import again with -files-only")
	}
	return nil
}
