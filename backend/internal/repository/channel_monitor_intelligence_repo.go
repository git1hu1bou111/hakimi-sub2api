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
	err := r.db.QueryRowContext(ctx, `SELECT checked_at,status,latency_ms,detail,COALESCE(expected,0),COALESCE(passed,0),COALESCE(failed,0),COALESCE(unavailable,0)
 FROM channel_monitor_group_fingerprints WHERE group_id=$1 AND model=$2 ORDER BY COALESCE(window_start,checked_at) DESC LIMIT 1`, id, model).Scan(&p.CheckedAt, &p.Status, &p.LatencyMs, &p.Detail, &p.Expected, &p.Passed, &p.Failed, &p.Unavailable)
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
	_, err := r.db.ExecContext(ctx, `INSERT INTO channel_monitor_group_fingerprints(group_id,checked_at,status,latency_ms,detail,model,window_start,expected,passed,failed,unavailable)
        VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)
        ON CONFLICT (group_id,model,window_start) DO UPDATE
        SET checked_at=EXCLUDED.checked_at,status=EXCLUDED.status,latency_ms=EXCLUDED.latency_ms,detail=EXCLUDED.detail,
            expected=EXCLUDED.expected,passed=EXCLUDED.passed,failed=EXCLUDED.failed,unavailable=EXCLUDED.unavailable
        WHERE channel_monitor_group_fingerprints.expected IS NOT NULL AND
            (channel_monitor_group_fingerprints.checked_at < EXCLUDED.checked_at OR
             (channel_monitor_group_fingerprints.checked_at = EXCLUDED.checked_at AND
              channel_monitor_group_fingerprints.unavailable > EXCLUDED.unavailable))`, id, p.CheckedAt, p.Status, p.LatencyMs, p.Detail, model, window, p.Expected, p.Passed, p.Failed, p.Unavailable)
	return err
}
func (r *intelligenceRepository) Prune(ctx context.Context, before time.Time) error {
	if _, err := r.db.ExecContext(ctx, "DELETE FROM channel_monitor_fingerprint_members WHERE window_start<$1", before); err != nil {
		return err
	}
	for _, table := range []string{"channel_monitor_group_fingerprints", "channel_monitor_account_fingerprints", "channel_monitor_intelligence_history", "channel_monitor_account_intelligence_history", "channel_monitor_account_group_results"} {
		if _, err := r.db.ExecContext(ctx, "DELETE FROM "+table+" WHERE checked_at<$1", before); err != nil {
			return err
		}
	}
	return nil
}
func (r *intelligenceRepository) History(ctx context.Context, model string, ids []int64, start, end time.Time, bucket time.Duration) (map[int64][]service.IntelligencePoint, error) {
	// Select a single real observation so the reason, counts and latency
	// belong to the same launch. Completion may cross the bucket boundary.
	rows, err := r.db.QueryContext(ctx, `SELECT DISTINCT ON (group_id,FLOOR(EXTRACT(EPOCH FROM COALESCE(window_start,checked_at))/$4))
        group_id,checked_at,status,latency_ms,detail,COALESCE(window_start,checked_at),
        COALESCE(expected,0),COALESCE(passed,0),COALESCE(failed,0),COALESCE(unavailable,0)
        FROM channel_monitor_group_fingerprints WHERE group_id=ANY($1)
        AND COALESCE(window_start,checked_at)>=$2 AND COALESCE(window_start,checked_at)<$3 AND model=$5
        ORDER BY group_id,FLOOR(EXTRACT(EPOCH FROM COALESCE(window_start,checked_at))/$4),
            CASE status WHEN 'red' THEN 3 WHEN 'yellow' THEN 2 ELSE 1 END DESC,checked_at DESC`,
		pq.Array(ids), start, end, int64(bucket.Seconds()), model)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64][]service.IntelligencePoint)
	for rows.Next() {
		var id int64
		var p service.IntelligencePoint
		if err := rows.Scan(&id, &p.CheckedAt, &p.Status, &p.LatencyMs, &p.Detail, &p.WindowStart, &p.Expected, &p.Passed, &p.Failed, &p.Unavailable); err != nil {
			return nil, err
		}
		p.Detail = service.FingerprintReason(p.Detail)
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
        SUM(COALESCE(passed,(status='green')::int)),
        SUM(COALESCE(failed,(status='yellow')::int)),
        CASE WHEN count(expected)=count(*) THEN SUM(expected) ELSE 0 END,
        SUM(COALESCE(unavailable,(status='red')::int)),
        CASE WHEN COUNT(DISTINCT detail) FILTER (WHERE status='red')>1 THEN 'partial'
          ELSE COALESCE(MAX(detail) FILTER (WHERE status='red'),'') END
		FROM channel_monitor_group_fingerprints
		WHERE model=$5 AND group_id=ANY($2) AND COALESCE(window_start,checked_at) >= $3 AND COALESCE(window_start,checked_at) < $4
		GROUP BY group_id, bucket_start ORDER BY group_id, bucket_start`,
		fmt.Sprintf("%d seconds", int(filter.Bucket.Seconds())), pq.Array(missing), filter.Start, filter.End, model)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var bucket service.IntelligenceAnswerBucket
		if err := rows.Scan(&id, &bucket.BucketStart, &bucket.Passed, &bucket.Failed, &bucket.Expected, &bucket.Unavailable, &bucket.Detail); err != nil {
			return nil, err
		}
		bucket.Detail = service.FingerprintReason(bucket.Detail)
		if bucket.Passed+bucket.Failed == 0 && bucket.Detail == "partial" {
			bucket.Detail = "unavailable"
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
