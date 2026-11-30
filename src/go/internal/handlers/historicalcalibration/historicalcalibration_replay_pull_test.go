package historicalcalibration

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zhaochy1990/stride/internal/cos"
	"github.com/zhaochy1990/stride/internal/tsstore"
)

type replayCurveRow struct {
	LabelID      string `gorm:"column:label_id"`
	TsBlobKey    string `gorm:"column:ts_blob_key"`
	TsPointCount *int   `gorm:"column:ts_point_count"`
	TsSHA256     string `gorm:"column:ts_sha256"`
}

func (r replayCurveRow) matches(blob tsstore.Blob, user string) bool {
	return blob.SHA256 == r.TsSHA256 && blob.UserID == user && blob.LabelID == r.LabelID &&
		(r.TsPointCount == nil || blob.PointCount == *r.TsPointCount)
}

func replayCOSStore(t *testing.T) *tsstore.COSStore {
	t.Helper()
	cli, err := cos.NewPrivateClient(cos.Config{
		SecretID: os.Getenv("STRIDE_T07_REPLAY_COS_SECRET_ID"), SecretKey: os.Getenv("STRIDE_T07_REPLAY_COS_SECRET_KEY"),
		Bucket: os.Getenv("STRIDE_T07_REPLAY_COS_BUCKET"), Region: os.Getenv("STRIDE_T07_REPLAY_COS_REGION"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return tsstore.NewCOSStore(cli)
}

func replayBlobStore(t *testing.T) tsstore.Store {
	t.Helper()
	if os.Getenv("STRIDE_T07_REPLAY_BROKER_STORE") == "file" {
		blobs, err := tsstore.NewFileStore(os.Getenv("STRIDE_T07_REPLAY_BLOBS"))
		if err != nil {
			t.Fatal(err)
		}
		return blobs
	}
	return replayCOSStore(t)
}

func TestHistoricalCalibrationPullReplayCurves(t *testing.T) {
	if os.Getenv("STRIDE_T07_REPLAY_PULL") == "" {
		t.Skip("opt-in devops#1103 real-data acceptance: set STRIDE_T07_REPLAY_PULL=1 with the replay env plus STRIDE_T07_REPLAY_COS_SECRET_ID/_SECRET_KEY/_BUCKET/_REGION to copy one athlete's curves from the timeseries bucket into STRIDE_T07_REPLAY_BLOBS; read-only on the bucket and the database")
	}
	user, _ := replayTarget(t)
	src := replayCOSStore(t)
	dir := os.Getenv("STRIDE_T07_REPLAY_BLOBS")
	dst, err := tsstore.NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	admin := openReplayAdmin(t)
	var rows []replayCurveRow
	if err := admin.db.Raw("SELECT label_id, ts_blob_key, ts_point_count, ts_sha256 FROM activities WHERE user_id = ? AND ts_blob_key IS NOT NULL ORDER BY label_id", user).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 {
		t.Fatalf("athlete %s has no curves to pull", user)
	}

	var mu sync.Mutex
	var failures []string
	pulled, kept, totalBytes := 0, 0, 0
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	started := time.Now()
	for _, row := range rows {
		wg.Add(1)
		go func(row replayCurveRow) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			if cached, err := dst.Get(ctx, row.TsBlobKey); err == nil {
				if blob, err := tsstore.DecodePoints(cached); err == nil && row.matches(blob, user) {
					mu.Lock()
					kept++
					totalBytes += len(cached)
					mu.Unlock()
					return
				}
			}
			payload, err := src.Get(ctx, row.TsBlobKey)
			if err == nil {
				var blob tsstore.Blob
				if blob, err = tsstore.DecodePoints(payload); err == nil && !row.matches(blob, user) {
					err = errors.New("curve does not match its activity row")
				}
			}
			if err == nil {
				err = dst.Put(ctx, row.TsBlobKey, payload)
			}
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failures = append(failures, fmt.Sprintf("%s: %v", row.LabelID, err))
				return
			}
			pulled++
			totalBytes += len(payload)
		}(row)
	}
	wg.Wait()
	if len(failures) > 0 {
		t.Fatalf("%d of %d curves failed:\n%s", len(failures), len(rows), strings.Join(failures[:min(len(failures), 10)], "\n"))
	}
	t.Logf("T07 replay curves user=%s total=%d pulled=%d already_present=%d bytes=%d bucket=%s/%s dir=%s took=%s",
		user, len(rows), pulled, kept, totalBytes, os.Getenv("STRIDE_T07_REPLAY_COS_BUCKET"), os.Getenv("STRIDE_T07_REPLAY_COS_REGION"), dir, time.Since(started).Round(time.Millisecond))
}
