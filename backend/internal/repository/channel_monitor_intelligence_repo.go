package repository

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
	gocache "github.com/patrickmn/go-cache"
	"golang.org/x/sync/semaphore"
)

type intelligenceRepository struct {
	db         *sql.DB
	answerGate *semaphore.Weighted
	answers    *gocache.Cache
}

func NewIntelligenceRepository(db *sql.DB) service.IntelligenceRepository {
	return &intelligenceRepository{
		db: db, answerGate: semaphore.NewWeighted(1), answers: gocache.New(15*time.Second, time.Minute),
	}
}

func (r *intelligenceRepository) ListGroups(ctx context.Context, ids []int64) ([]service.IntelligenceGroup, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT id,name FROM groups WHERE deleted_at IS NULL AND status='active'
		AND platform='openai' AND (cardinality($1::bigint[])=0 OR id=ANY($1)) ORDER BY id`, pq.Array(nonNilInt64(ids)))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []service.IntelligenceGroup
	for rows.Next() {
		var g service.IntelligenceGroup
		if err := rows.Scan(&g.ID, &g.Name); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func nonNilInt64(ids []int64) []int64 {
	if ids == nil {
		return []int64{}
	}
	return ids
}

func (r *intelligenceRepository) KeyCandidates(ctx context.Context, groupID int64) ([]int64, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT k.id FROM api_keys k JOIN users u ON u.id=k.user_id
		WHERE k.group_id=$1 AND k.deleted_at IS NULL AND k.status='active'
		AND (k.expires_at IS NULL OR k.expires_at>NOW()) AND (k.quota=0 OR k.quota_used<k.quota)
		AND u.deleted_at IS NULL AND u.status='active'
		ORDER BY (u.role='admin') DESC, (k.name LIKE '勿删！%uptime专用') DESC,k.id`, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (r *intelligenceRepository) AdminIDs(ctx context.Context) ([]int64, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT id FROM users WHERE role='admin' AND status='active' AND deleted_at IS NULL ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (r *intelligenceRepository) Latest(ctx context.Context, model string, id int64) (*service.IntelligencePoint, error) {
	var p service.IntelligencePoint
	err := r.db.QueryRowContext(ctx, `SELECT checked_at,status,latency_ms,detail FROM channel_monitor_group_fingerprints WHERE group_id=$1 AND model=$2 ORDER BY checked_at DESC LIMIT 1`, id, model).Scan(&p.CheckedAt, &p.Status, &p.LatencyMs, &p.Detail)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return &p, err
}
func (r *intelligenceRepository) Save(ctx context.Context, model string, id int64, p service.IntelligencePoint) error {
	window := p.WindowStart
	if window.IsZero() {
		window = p.CheckedAt
	}
	_, err := r.db.ExecContext(ctx, `INSERT INTO channel_monitor_group_fingerprints(group_id,checked_at,status,latency_ms,detail,model,window_start) VALUES($1,$2,$3,$4,$5,$6,$7)
        ON CONFLICT (group_id,model,window_start) DO UPDATE
        SET checked_at=EXCLUDED.checked_at,status=EXCLUDED.status,latency_ms=EXCLUDED.latency_ms,detail=EXCLUDED.detail
        WHERE channel_monitor_group_fingerprints.checked_at < EXCLUDED.checked_at`, id, p.CheckedAt, p.Status, p.LatencyMs, p.Detail, model, window)
	return err
}
func (r *intelligenceRepository) Prune(ctx context.Context, before time.Time) error {
	for _, table := range []string{"channel_monitor_group_fingerprints", "channel_monitor_account_fingerprints", "channel_monitor_intelligence_history", "channel_monitor_account_intelligence_history", "channel_monitor_account_group_results"} {
		if _, err := r.db.ExecContext(ctx, "DELETE FROM "+table+" WHERE checked_at<$1", before); err != nil {
			return err
		}
	}
	return nil
}
func (r *intelligenceRepository) History(ctx context.Context, model string, ids []int64, start, end time.Time, bucket time.Duration) (map[int64][]service.IntelligencePoint, error) {
	// One representative per chart bucket: worst result wins, while checked_at
	// remains the latest actual sample (not a fabricated historical timestamp).
	rows, err := r.db.QueryContext(ctx, `SELECT group_id,MAX(checked_at),
		CASE MAX(CASE status WHEN 'red' THEN 3 WHEN 'yellow' THEN 2 ELSE 1 END)
			WHEN 3 THEN 'red' WHEN 2 THEN 'yellow' ELSE 'green' END, MAX(latency_ms),
			CASE WHEN BOOL_OR(status='red' AND detail='timeout') THEN 'timeout'
				WHEN BOOL_OR(status='red' AND detail='unavailable') THEN 'unavailable'
				ELSE '' END
		FROM channel_monitor_group_fingerprints WHERE group_id=ANY($1) AND checked_at>=$2 AND checked_at<$3 AND model=$5
		GROUP BY group_id,FLOOR(EXTRACT(EPOCH FROM checked_at)/$4) ORDER BY group_id,MAX(checked_at)`,
		pq.Array(ids), start, end, int64(bucket.Seconds()), model)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64][]service.IntelligencePoint)
	for rows.Next() {
		var id int64
		var p service.IntelligencePoint
		if err := rows.Scan(&id, &p.CheckedAt, &p.Status, &p.LatencyMs, &p.Detail); err != nil {
			return nil, err
		}
		out[id] = append(out[id], p)
	}
	return out, rows.Err()
}

func (r *intelligenceRepository) AnswerBuckets(ctx context.Context, model string, ids []int64, filter service.ChannelMonitorV2Filter) (map[int64][]service.IntelligenceAnswerBucket, error) {
	// Concurrent viewers often request overlapping groups. Only query the
	// authorized groups missing from this grid and bound the optional read.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := r.answerGate.Acquire(ctx, 1); err != nil {
		return nil, err
	}
	defer r.answerGate.Release(1)
	grid := model + ":" + fmt.Sprintf("%d:%d:%d:%t:", filter.Start.Unix(), filter.End.Unix(), filter.Bucket, filter.TrailingMinutes)
	out := make(map[int64][]service.IntelligenceAnswerBucket, len(ids))
	var missing []int64
	for _, id := range ids {
		if value, ok := r.answers.Get(grid + strconv.FormatInt(id, 10)); ok {
			out[id] = value.([]service.IntelligenceAnswerBucket)
		} else {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return out, nil
	}
	bin := channelMonitorV2BucketExpr(filter, "COALESCE(window_start,checked_at)")
	rows, err := r.db.QueryContext(ctx, `SELECT group_id, `+bin+` AS bucket_start,
		COUNT(*) FILTER (WHERE status='green'), COUNT(*) FILTER (WHERE status='yellow')
		FROM channel_monitor_group_fingerprints
		WHERE model=$5 AND group_id=ANY($2) AND COALESCE(window_start,checked_at) >= $3 AND COALESCE(window_start,checked_at) < $4 AND status IN ('green','yellow')
		GROUP BY group_id, bucket_start ORDER BY group_id, bucket_start`,
		fmt.Sprintf("%d seconds", int(filter.Bucket.Seconds())), pq.Array(missing), filter.Start, filter.End, model)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var bucket service.IntelligenceAnswerBucket
		if err := rows.Scan(&id, &bucket.BucketStart, &bucket.Passed, &bucket.Failed); err != nil {
			return nil, err
		}
		out[id] = append(out[id], bucket)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, id := range missing {
		r.answers.SetDefault(grid+strconv.FormatInt(id, 10), out[id])
	}
	return out, nil
}
