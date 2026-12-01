package httpapi

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"time"
)

type trafficPoint struct {
	At    int64       `json:"at"`
	Usage *cycleBytes `json:"usage"`
}

type trafficSeries struct {
	OutboundNames map[string]string `json:"outbound_names,omitempty"`
	Dimensions    []string          `json:"dimensions,omitempty"`
	Metric        string            `json:"metric"`
	Step          int64             `json:"step"`
	AsOf          int64             `json:"as_of"`
	Points        []trafficPoint    `json:"points"`
}

func (a *api) trafficHistory(personal bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := resourceID(r)
		if err != nil {
			a.resourceError(w, err)
			return
		}
		metric := r.URL.Query().Get("metric")
		if metric == "" {
			metric = "user"
		}
		if metric != "user" && (personal || metric != "interface" && metric != "forwarded" && metric != "inbound" && metric != "outbound") {
			a.resourceError(w, invalid("metric", "请选择用户、网卡、入站、实际出站或托管转发流量；用户详情仅支持用户流量。"))
			return
		}
		step, count := int64(3600), 24
		switch r.URL.Query().Get("range") {
		case "", "24h":
		case "7d":
			step, count = 86400, 7
		case "30d":
			step, count = 86400, 30
		default:
			a.resourceError(w, invalid("range", "请选择最近 24 小时、7 天或 30 天。"))
			return
		}
		conn, err := a.readDB()
		if err != nil {
			a.resourceError(w, err)
			return
		}
		tx, err := conn.BeginTx(r.Context(), &sql.TxOptions{ReadOnly: true})
		if err != nil {
			a.resourceError(w, fmt.Errorf("begin traffic history: %w", err))
			return
		}
		defer tx.Rollback()
		series, err := readTrafficHistory(r.Context(), tx, personal, id, metric, time.Now(), step, count, r.URL.Query().Get("dimension"))
		if err != nil {
			a.resourceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, series)
	}
}

func readTrafficHistory(ctx context.Context, tx *sql.Tx, personal bool, id int64, metric string, now time.Time, step int64, count int, dimension ...string) (trafficSeries, error) {
	series := trafficSeries{Metric: metric, Step: step, AsOf: now.Unix(), Points: make([]trafficPoint, count)}
	start := now.Unix()/step*step - int64(count-1)*step
	for i := range series.Points {
		series.Points[i].At = start + int64(i)*step
	}
	hour := now.UTC().Truncate(time.Hour)
	var scope int64
	ownerQuery := "SELECT id FROM servers WHERE id=? AND status<>'removed'"
	if personal {
		ownerQuery = "SELECT alert_identity FROM users WHERE id=?"
	}
	if err := tx.QueryRowContext(ctx, ownerQuery, id).Scan(&scope); err != nil {
		return series, fmt.Errorf("read traffic history owner: %w", err)
	}
	query := "SELECT bucket,up,down FROM traffic_hours WHERE server_id=? AND kind=? AND bucket>=? AND bucket<=?"
	args := []any{id, metric, start, hour.Unix()}
	if personal {
		query = "SELECT bucket,up,down FROM traffic_hours WHERE user_id=? AND identity=? AND kind='user' AND bucket>=? AND bucket<=?"
		args = []any{id, scope, start, hour.Unix()}
	} else if metric == "inbound" || metric == "outbound" {
		column := "target"
		if metric == "inbound" {
			column = "inbound_tag || ' (#' || inbound_id || ')'"
		}
		clause := " FROM route_hours WHERE server_id=? AND bucket>=? AND bucket<=?"
		args = []any{id, start, hour.Unix()}
		labels, err := tx.QueryContext(ctx, "SELECT DISTINCT "+column+clause+" ORDER BY 1", args...)
		if err != nil {
			return series, err
		}
		for labels.Next() {
			var label string
			if err := labels.Scan(&label); err != nil {
				labels.Close()
				return series, err
			}
			series.Dimensions = append(series.Dimensions, label)
		}
		err = labels.Err()
		labels.Close()
		if err != nil {
			return series, err
		}
		if metric == "outbound" {
			rows, err := tx.QueryContext(ctx, "SELECT 's:'||id,name FROM servers UNION ALL SELECT 'p:'||id,name FROM proxies")
			if err != nil {
				return series, err
			}
			defer rows.Close()
			series.OutboundNames = map[string]string{}
			for rows.Next() {
				var key, name string
				if err := rows.Scan(&key, &name); err != nil {
					return series, err
				}
				series.OutboundNames[key] = name
			}
			if err := rows.Err(); err != nil {
				return series, err
			}
			rows.Close()
		}
		query = "SELECT bucket,up,down" + clause
		if len(dimension) > 0 && dimension[0] != "" {
			query += " AND " + column + "=?"
			args = append(args, dimension[0])
		}
	} else if metric == "interface" {
		// Clip the unfinished hour to this read, including only arrived samples.
		query = `SELECT bucket,up,down FROM traffic_hours WHERE server_id=? AND kind='interface' AND bucket>=? AND bucket<?
            UNION ALL SELECT sampled_at/1000000000,tx,rx FROM server_traffic_samples WHERE server_id=? AND sampled_at>=? AND sampled_at<=?`
		args = []any{id, start, hour.Unix(), id, hour.UnixNano(), now.UnixNano()}
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return series, fmt.Errorf("read hourly traffic: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var at int64
		var usage cycleBytes
		if err := rows.Scan(&at, &usage.Up, &usage.Down); err != nil {
			return series, fmt.Errorf("read traffic point: %w", err)
		}
		point := &series.Points[(at-start)/step]
		if point.Usage == nil {
			point.Usage = new(cycleBytes)
		}
		point.Usage.add(usage)
	}
	return series, rows.Err()
}
