package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-errors/errors"

	"github.com/dchest/uniuri"
	"github.com/hantabaru1014/baru-reso-headless-controller/adapter/converter"
	"github.com/hantabaru1014/baru-reso-headless-controller/adapter/hostconnector"
	"github.com/hantabaru1014/baru-reso-headless-controller/config"
	"github.com/hantabaru1014/baru-reso-headless-controller/db"
	"github.com/hantabaru1014/baru-reso-headless-controller/domain"
	"github.com/hantabaru1014/baru-reso-headless-controller/domain/entity"
	headlessv1 "github.com/hantabaru1014/baru-reso-headless-controller/pbgen/headless/v1"
	"github.com/hantabaru1014/baru-reso-headless-controller/usecase/port"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/encoding/protojson"
)

const (
	// createHostCleanupTimeout は CreateHost 失敗時にコンテナを補償停止するのに与える上限時間.
	createHostCleanupTimeout = 30 * time.Second
	// createHostCleanupStopGrace は補償停止時に container Stop に与える grace period (秒).
	createHostCleanupStopGrace = 10
)

var _ port.HeadlessHostRepository = (*HeadlessHostRepository)(nil)

type HeadlessHostRepository struct {
	q         *db.Queries
	connector hostconnector.HostConnector
	grpcCfg   *config.GRPCConfig

	// restarting は Restart 実行中のホスト ID の集合. 同じホストへの Restart を
	// 呼び出し経路 (async job / upgrade orchestrator / 停止ホストの自動起動) に関係なく
	// 1 本に絞るために使う.
	restartingMu sync.Mutex
	restarting   map[string]struct{}
}

func NewHeadlessHostRepository(q *db.Queries, connector hostconnector.HostConnector, grpcCfg *config.GRPCConfig) *HeadlessHostRepository {
	return &HeadlessHostRepository{
		q:          q,
		connector:  connector,
		grpcCfg:    grpcCfg,
		restarting: make(map[string]struct{}),
	}
}

// UpdateHostSettings implements port.HeadlessHostRepository.
func (h *HeadlessHostRepository) UpdateHostSettings(ctx context.Context, id string, settings *entity.HeadlessHostSettings) error {
	json, err := protojson.Marshal(converter.HeadlessHostSettingsToStartupConfigProto(settings))
	if err != nil {
		return errors.Wrap(err, 0)
	}

	return h.q.UpdateHostLastStartupConfig(ctx, db.UpdateHostLastStartupConfigParams{
		ID:                id,
		LastStartupConfig: json,
	})
}

// UpdateAutoUpdatePolicy implements port.HeadlessHostRepository.
func (h *HeadlessHostRepository) UpdateAutoUpdatePolicy(ctx context.Context, id string, policy entity.HostAutoUpdatePolicy) error {
	return h.q.UpdateHostAutoUpdatePolicy(ctx, db.UpdateHostAutoUpdatePolicyParams{
		ID:               id,
		AutoUpdatePolicy: int32(policy),
	})
}

// GetGroupID implements port.HeadlessHostRepository.
// DB のみで完結する軽量メソッド (RUNNING host への container RPC を起こさない).
func (h *HeadlessHostRepository) GetGroupID(ctx context.Context, id string) (string, error) {
	host, err := h.q.GetHost(ctx, id)
	if err != nil {
		return "", errors.WrapPrefix(convertDBErr(err), "headless host", 0)
	}

	return host.GroupID, nil
}

// GetStatus implements port.HeadlessHostRepository.
func (h *HeadlessHostRepository) GetStatus(ctx context.Context, id string) (entity.HeadlessHostStatus, error) {
	host, err := h.q.GetHost(ctx, id)
	if err != nil {
		return entity.HeadlessHostStatus_UNKNOWN, errors.WrapPrefix(convertDBErr(err), "headless host", 0)
	}

	return entity.HeadlessHostStatus(host.Status), nil
}

// Find implements port.HeadlessHostRepository.
func (h *HeadlessHostRepository) Find(ctx context.Context, id string, fetchOptions port.HeadlessHostFetchOptions) (*entity.HeadlessHost, error) {
	host, err := h.q.GetHost(ctx, id)
	if err != nil {
		return nil, errors.WrapPrefix(convertDBErr(err), "headless host", 0)
	}

	return h.dbToEntity(ctx, &host, fetchOptions)
}

// GetLogs implements port.HeadlessHostRepository.
func (h *HeadlessHostRepository) GetLogs(ctx context.Context, params port.GetLogsParams) (port.LogLineList, bool, error) {
	tag := containerLogTag(params.HostID, params.InstanceID)
	// 1件多く取得して、取得方向にさらにログがあるかを判定する
	fetchLimit := params.Limit + 1

	var (
		rows []db.ContainerLog
		err  error
	)

	if params.Newer {
		rows, err = h.q.GetContainerLogsAfter(ctx, db.GetContainerLogsAfterParams{
			Tag:     tag,
			AfterID: params.CursorID,
			MaxRows: fetchLimit,
		})
	} else {
		rows, err = h.q.GetContainerLogsBefore(ctx, db.GetContainerLogsBeforeParams{
			Tag:      tag,
			BeforeID: params.CursorID,
			MaxRows:  fetchLimit,
		})
	}

	if err != nil {
		return nil, false, errors.Wrap(err, 0)
	}

	// どちらのクエリもカーソルに近い順で返すので、余分な1件は常に末尾
	hasMore := len(rows) > int(params.Limit)
	if hasMore {
		rows = rows[:params.Limit]
	}

	logs := make(port.LogLineList, 0, len(rows))

	for _, row := range rows {
		if logLine, err := parseContainerLogRow(row); err == nil {
			logs = append(logs, logLine)
		}
	}

	if !params.Newer {
		slices.Reverse(logs) // 時系列順に反転
	}

	return logs, hasMore, nil
}

// SearchLog implements port.HeadlessHostRepository.
func (h *HeadlessHostRepository) SearchLog(ctx context.Context, params port.SearchLogParams) (int64, bool, error) {
	tag := containerLogTag(params.HostID, params.InstanceID)
	pattern := "%" + likeEscaper.Replace(params.Query) + "%"

	var (
		id  pgtype.Int8
		err error
	)

	if params.Newer {
		id, err = h.q.SearchContainerLogAfter(ctx, db.SearchContainerLogAfterParams{
			Tag:     tag,
			AfterID: params.CursorID,
			Pattern: pattern,
		})
	} else {
		id, err = h.q.SearchContainerLogBefore(ctx, db.SearchContainerLogBeforeParams{
			Tag:      tag,
			BeforeID: params.CursorID,
			Pattern:  pattern,
		})
	}

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, false, nil
		}

		return 0, false, errors.Wrap(err, 0)
	}

	return id.Int64, true, nil
}

// likeEscaper は LIKE / ILIKE のワイルドカードとエスケープ文字をリテラルとして一致させるためのもの.
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// containerLogTag は FluentBit がコンテナログに付けるタグ (headless-{hostID}-{instanceID}) を構築する.
func containerLogTag(hostID string, instanceID int32) pgtype.Text {
	return pgtype.Text{String: fmt.Sprintf("headless-%s-%d", hostID, instanceID), Valid: true}
}

// GetInstanceTimestamps implements port.HeadlessHostRepository.
func (h *HeadlessHostRepository) GetInstanceTimestamps(ctx context.Context, hostID string) (port.InstanceTimestampList, error) {
	rows, err := h.q.GetInstanceTimestamps(ctx, pgtype.Text{String: hostID, Valid: true})
	if err != nil {
		return nil, errors.Wrap(err, 0)
	}

	result := make(port.InstanceTimestampList, 0, len(rows))

	for _, row := range rows {
		var firstLogAt, lastLogAt *int64

		if ts, ok := row.FirstLogAt.(time.Time); ok {
			unix := ts.Unix()
			firstLogAt = &unix
		}

		if ts, ok := row.LastLogAt.(time.Time); ok {
			unix := ts.Unix()
			lastLogAt = &unix
		}

		result = append(result, &port.InstanceTimestamp{
			InstanceID: row.InstanceID,
			FirstLogAt: firstLogAt,
			LastLogAt:  lastLogAt,
			LogCount:   row.LogCount,
		})
	}

	return result, nil
}

// GetRpcClient implements port.HeadlessHostRepository.
func (h *HeadlessHostRepository) GetRpcClient(ctx context.Context, id string) (headlessv1.HeadlessControlServiceClient, error) {
	host, err := h.q.GetHost(ctx, id)
	if err != nil {
		return nil, errors.WrapPrefix(convertDBErr(err), "headless host", 0)
	}

	connector, err := h.getConnector(host.ConnectorType)
	if err != nil {
		return nil, errors.Wrap(err, 0)
	}

	return connector.GetRpcClient(ctx, hostconnector.HostConnectString(host.ConnectString))
}

// ListAll implements port.HeadlessHostRepository.
func (h *HeadlessHostRepository) ListAll(ctx context.Context, fetchOptions port.HeadlessHostFetchOptions) (entity.HeadlessHostList, error) {
	hosts, err := h.q.ListHosts(ctx)
	if err != nil {
		return nil, errors.WrapPrefix(convertDBErr(err), "headless host", 0)
	}

	return h.dbHostsToEntities(ctx, hosts, fetchOptions), nil
}

// ListPaged implements port.HeadlessHostRepository.
func (h *HeadlessHostRepository) ListPaged(ctx context.Context, opts port.HostListPageOptions) (*port.HostListPageResult, error) {
	// GroupIDs == nil → sqlc.narg('group_ids') を NULL にして全件対象.
	// GroupIDs == [] or [...] → ANY 絞り込み. 空配列の場合は結果ゼロ件.
	rows, err := h.q.ListHostsPaged(ctx, db.ListHostsPagedParams{
		PageOffset: opts.PageIndex * opts.PageSize,
		PageSize:   opts.PageSize,
		GroupIds:   opts.GroupIDs,
	})
	if err != nil {
		return nil, errors.WrapPrefix(convertDBErr(err), "headless host", 0)
	}

	hosts := make([]db.Host, 0, len(rows))
	for _, row := range rows {
		hosts = append(hosts, row.Host)
	}

	result := &port.HostListPageResult{
		Hosts: h.dbHostsToEntities(ctx, hosts, opts.FetchOptions),
	}
	if len(rows) > 0 {
		result.TotalCount = int32(rows[0].TotalCount) //nolint:gosec // G115: total_count はテーブル件数で int32 範囲を超えない
	}

	return result, nil
}

// ListRunningByAccount implements port.HeadlessHostRepository.
func (h *HeadlessHostRepository) ListRunningByAccount(ctx context.Context, groupID, accountId string) (entity.HeadlessHostList, error) {
	hosts, err := h.q.ListRunningHostsByAccount(ctx, db.ListRunningHostsByAccountParams{
		GroupID:   groupID,
		AccountID: accountId,
	})
	if err != nil {
		return nil, errors.WrapPrefix(convertDBErr(err), "headless host", 0)
	}

	var result entity.HeadlessHostList
	for _, host := range hosts {
		result = append(result, &entity.HeadlessHost{
			ID:               host.ID,
			Name:             host.Name,
			AccountId:        host.AccountID,
			Status:           entity.HeadlessHostStatus(host.Status),
			AutoUpdatePolicy: entity.HostAutoUpdatePolicy(host.AutoUpdatePolicy),
			GroupID:          host.GroupID,
			CreatedBy:        ptrFromText(host.CreatedBy),
		})
	}

	return result, nil
}

// Rename implements port.HeadlessHostRepository.
func (h *HeadlessHostRepository) Rename(ctx context.Context, id string, newName string) error {
	return h.q.UpdateHostName(ctx, db.UpdateHostNameParams{
		ID:   id,
		Name: newName,
	})
}

// Restart implements port.HeadlessHostRepository.
// 同じホストの Restart が実行中なら待たずに domain.ErrHostRestartInProgress を返す.
func (h *HeadlessHostRepository) Restart(ctx context.Context, id string, newStartupConfig port.HeadlessHostStartParams, timeoutSeconds int) error {
	unlock, ok := h.tryLockRestart(id)
	if !ok {
		return errors.WrapPrefix(domain.ErrHostRestartInProgress, "headless host "+id, 0)
	}
	defer unlock()

	dbHost, err := h.q.GetHost(ctx, id)
	if err != nil {
		return errors.WrapPrefix(convertDBErr(err), "headless host", 0)
	}

	connector, err := h.getConnector(dbHost.ConnectorType)
	if err != nil {
		return errors.Wrap(err, 0)
	}

	connectStr := hostconnector.HostConnectString(dbHost.ConnectString)
	wasRunning := dbHost.Status == int32(entity.HeadlessHostStatus_RUNNING)

	_ = h.q.UpdateHostStatus(ctx, db.UpdateHostStatusParams{
		ID:     id,
		Status: int32(entity.HeadlessHostStatus_STOPPING),
	})

	if wasRunning {
		err = connector.Stop(ctx, connectStr, timeoutSeconds)
		if err != nil {
			return errors.Wrap(err, 0)
		}
	}

	// Restart の度に旧コンテナを掃除する (auto upgrade だと Restart が
	// 高頻度なので残骸が Docker daemon に積み上がる)。Remove は対象が
	// 存在しないとき nil を返すので無条件に呼んで安全。
	err = connector.Remove(ctx, connectStr)
	if err != nil {
		return errors.Wrap(err, 0)
	}

	err = h.q.UpdateHostMemo(ctx, db.UpdateHostMemoParams{
		ID: id,
		Memo: pgtype.Text{
			Valid:  true,
			String: newStartupConfig.Memo,
		},
	})
	if err != nil {
		return errors.WrapPrefix(convertDBErr(err), "headless host", 0)
	}

	err = h.q.UpdateHostAutoUpdatePolicy(ctx, db.UpdateHostAutoUpdatePolicyParams{
		ID:               id,
		AutoUpdatePolicy: int32(newStartupConfig.AutoUpdatePolicy),
	})
	if err != nil {
		return errors.WrapPrefix(convertDBErr(err), "headless host", 0)
	}

	_ = h.q.UpdateHostStatus(ctx, db.UpdateHostStatusParams{
		ID:     id,
		Status: int32(entity.HeadlessHostStatus_STARTING),
	})

	instanceCount, err := h.q.IncrementHostInstanceCount(ctx, id)
	if err != nil {
		return errors.WrapPrefix(convertDBErr(err), "headless host", 0)
	}

	hostStartParams := hostconnector.HostStartParams{
		ID:                id,
		InstanceId:        instanceCount,
		ContainerImageTag: newStartupConfig.ContainerImageTag,
		HeadlessAccount:   newStartupConfig.HeadlessAccount,
		StartupConfig:     newStartupConfig.StartupConfig,
	}

	newConnectStr, err := connector.Start(ctx, hostStartParams)
	if err != nil {
		return errors.Wrap(err, 0)
	}

	err = h.q.UpdateHostConnectString(ctx, db.UpdateHostConnectStringParams{
		ID:            id,
		ConnectString: string(newConnectStr),
	})
	if err != nil {
		return errors.WrapPrefix(convertDBErr(err), "headless host", 0)
	}

	_ = h.q.UpdateHostStatus(ctx, db.UpdateHostStatusParams{
		ID:     id,
		Status: int32(entity.HeadlessHostStatus_RUNNING),
	})

	json, err := protojson.Marshal(newStartupConfig.StartupConfig)
	if err != nil {
		return errors.Wrap(err, 0)
	}

	err = h.q.UpdateHostLastStartupConfig(ctx, db.UpdateHostLastStartupConfigParams{
		ID:                id,
		LastStartupConfig: json,
	})
	if err != nil {
		return errors.WrapPrefix(convertDBErr(err), "headless host", 0)
	}

	return nil
}

// Start implements port.HeadlessHostRepository.
func (h *HeadlessHostRepository) Start(ctx context.Context, connector port.HostConnectorType, params port.HeadlessHostStartParams, userId *string) (string, error) {
	connectorImpl, err := h.getConnector(string(connector))
	if err != nil {
		return "", errors.Wrap(err, 0)
	}

	json, err := protojson.Marshal(params.StartupConfig)
	if err != nil {
		return "", errors.Wrap(err, 0)
	}

	id := uniuri.New()

	// 空文字 userId は NULL 扱いにする (empty string と NULL を混在させない).
	createdBy := pgtype.Text{}
	if userId != nil && *userId != "" {
		createdBy.String = *userId
		createdBy.Valid = true
	}

	startParams := hostconnector.HostStartParams{
		ID:                id,
		InstanceId:        1,
		ContainerImageTag: params.ContainerImageTag,
		HeadlessAccount:   params.HeadlessAccount,
		StartupConfig:     params.StartupConfig,
	}

	newConnectStr, err := connectorImpl.Start(ctx, startParams)
	if err != nil {
		return "", errors.Wrap(err, 0)
	}

	dbHost, err := h.q.CreateHost(ctx, db.CreateHostParams{
		ID:                             id,
		Name:                           params.Name,
		Status:                         int32(entity.HeadlessHostStatus_RUNNING),
		AccountID:                      params.HeadlessAccount.ResoniteID,
		CreatedBy:                      createdBy,
		GroupID:                        params.GroupID,
		LastStartupConfig:              json,
		LastStartupConfigSchemaVersion: 1,
		ConnectorType:                  string(connector),
		ConnectString:                  string(newConnectStr),
		AutoUpdatePolicy:               int32(params.AutoUpdatePolicy),
		Memo: pgtype.Text{
			Valid:  true,
			String: params.Memo,
		},
		StartedAt: pgtype.Timestamptz{
			Valid: true,
			Time:  time.Now(),
		},
		InstanceCount: 1,
	})
	if err != nil {
		// DB INSERT が失敗するとコンテナだけ起動した孤児状態が残る. docker-event-watcher
		// は GetHostByContainerID で見つからない event を素通りするため自動回復できず、
		// 運用者が brhcli import-legacy-hosts を手動で叩くしか復旧手段が無い.
		// Start() 直後はまだ skyfrost 認証も world 起動も完了しておらずユーザーセッションは
		// 存在しないので、Stop + Remove で巻き戻すのが安全. 補償自体の失敗は warning に留め
		// 元の DB エラーを優先して返す. ctx が canceled でも補償は走らせたいので detach する.
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), createHostCleanupTimeout)
		defer cleanupCancel()

		if stopErr := connectorImpl.Stop(cleanupCtx, newConnectStr, createHostCleanupStopGrace); stopErr != nil {
			slog.Warn("headless_host_repository: failed to stop container after CreateHost error",
				"connect_string", string(newConnectStr), "stop_error", stopErr)
		}

		if rmErr := connectorImpl.Remove(cleanupCtx, newConnectStr); rmErr != nil {
			slog.Warn("headless_host_repository: failed to remove container after CreateHost error",
				"connect_string", string(newConnectStr), "remove_error", rmErr)
		}

		return "", errors.WrapPrefix(convertDBErr(err), "headless host", 0)
	}

	return dbHost.ID, nil
}

// Stop implements port.HeadlessHostRepository.
func (h *HeadlessHostRepository) Stop(ctx context.Context, id string, timeoutSeconds int) error {
	dbHost, err := h.q.GetHost(ctx, id)
	if err != nil {
		return errors.WrapPrefix(convertDBErr(err), "headless host", 0)
	}

	connector, err := h.getConnector(dbHost.ConnectorType)
	if err != nil {
		return errors.Wrap(err, 0)
	}

	_ = h.q.UpdateHostStatus(ctx, db.UpdateHostStatusParams{
		ID:     dbHost.ID,
		Status: int32(entity.HeadlessHostStatus_STOPPING),
	})

	client, err := connector.GetRpcClient(ctx, hostconnector.HostConnectString(dbHost.ConnectString))
	if err != nil {
		return errors.Wrap(err, 0)
	}

	startupConfig, err := client.GetStartupConfigToRestore(ctx, &headlessv1.GetStartupConfigToRestoreRequest{
		IncludeStartWorlds: true,
	})
	if err != nil {
		return errors.Wrap(err, 0)
	}

	json, err := protojson.Marshal(startupConfig.GetStartupConfig())
	if err != nil {
		return errors.Wrap(err, 0)
	}

	err = h.q.UpdateHostLastStartupConfig(ctx, db.UpdateHostLastStartupConfigParams{
		ID:                dbHost.ID,
		LastStartupConfig: json,
	})
	if err != nil {
		return errors.WrapPrefix(convertDBErr(err), "headless host", 0)
	}

	err = connector.Stop(ctx, hostconnector.HostConnectString(dbHost.ConnectString), timeoutSeconds)
	if err != nil {
		return errors.Wrap(err, 0)
	}

	_ = h.q.UpdateHostStatus(ctx, db.UpdateHostStatusParams{
		ID:     dbHost.ID,
		Status: int32(entity.HeadlessHostStatus_EXITED),
	})

	return nil
}

// Kill implements port.HeadlessHostRepository.
func (h *HeadlessHostRepository) Kill(ctx context.Context, id string) error {
	dbHost, err := h.q.GetHost(ctx, id)
	if err != nil {
		return errors.WrapPrefix(convertDBErr(err), "headless host", 0)
	}

	connector, err := h.getConnector(dbHost.ConnectorType)
	if err != nil {
		return errors.Wrap(err, 0)
	}

	_ = h.q.UpdateHostStatus(ctx, db.UpdateHostStatusParams{
		ID:     dbHost.ID,
		Status: int32(entity.HeadlessHostStatus_STOPPING),
	})

	err = connector.Kill(ctx, hostconnector.HostConnectString(dbHost.ConnectString))
	if err != nil {
		return errors.Wrap(err, 0)
	}

	_ = h.q.UpdateHostStatus(ctx, db.UpdateHostStatusParams{
		ID:     dbHost.ID,
		Status: int32(entity.HeadlessHostStatus_EXITED),
	})

	return nil
}

// Delete implements port.HeadlessHostRepository.
func (h *HeadlessHostRepository) Delete(ctx context.Context, id string) error {
	dbHost, err := h.q.GetHost(ctx, id)
	if err != nil {
		if errors.Is(convertDBErr(err), domain.ErrNotFound) {
			return nil
		}

		return errors.WrapPrefix(convertDBErr(err), "headless host", 0)
	}

	connector, err := h.getConnector(dbHost.ConnectorType)
	if err != nil {
		return errors.Wrap(err, 0)
	}

	err = connector.Remove(ctx, hostconnector.HostConnectString(dbHost.ConnectString))
	if err != nil {
		return errors.Wrap(err, 0)
	}

	err = h.q.DeleteContainerLogsByHostID(ctx, pgtype.Text{String: id, Valid: true})
	if err != nil {
		return errors.Wrap(err, 0)
	}

	return h.q.DeleteHost(ctx, id)
}

// dbHostsToEntities は db.Host のスライスを並列で entity.HeadlessHost に変換する。
// 取得失敗時は DB の基本情報だけを持つ最小限の entity を返す。
func (h *HeadlessHostRepository) dbHostsToEntities(ctx context.Context, hosts []db.Host, fetchOptions port.HeadlessHostFetchOptions) entity.HeadlessHostList {
	type hostResult struct {
		index int
		host  *entity.HeadlessHost
		err   error
	}

	resultChan := make(chan hostResult, len(hosts))

	var wg sync.WaitGroup

	for i, host := range hosts {
		wg.Add(1)

		go func(index int, dbHost db.Host) {
			defer wg.Done()
			// Use timeout context for each host fetch
			timeoutCtx, cancel := context.WithTimeout(ctx, h.grpcCfg.CallTimeout)
			defer cancel()

			entityHost, err := h.dbToEntity(timeoutCtx, &dbHost, fetchOptions)
			resultChan <- hostResult{index: index, host: entityHost, err: err}
		}(i, host)
	}

	go func() {
		wg.Wait()
		close(resultChan)
	}()

	result := make(entity.HeadlessHostList, len(hosts))
	successCount := 0

	for r := range resultChan {
		if r.err != nil {
			slog.Warn("Failed to fetch host info", "host_id", hosts[r.index].ID, "error", r.err)

			result[r.index] = &entity.HeadlessHost{
				ID:               hosts[r.index].ID,
				Name:             hosts[r.index].Name,
				AccountId:        hosts[r.index].AccountID,
				Status:           entity.HeadlessHostStatus_UNKNOWN,
				AutoUpdatePolicy: entity.HostAutoUpdatePolicy(hosts[r.index].AutoUpdatePolicy),
				InstanceId:       hosts[r.index].InstanceCount,
				GroupID:          hosts[r.index].GroupID,
				CreatedBy:        ptrFromText(hosts[r.index].CreatedBy),
			}
			if hosts[r.index].Memo.Valid {
				result[r.index].Memo = hosts[r.index].Memo.String
			}
		} else {
			result[r.index] = r.host
			successCount++
		}
	}

	slog.Debug("dbHostsToEntities completed", "total", len(hosts), "success", successCount)

	return result
}

func parseContainerLogRow(row db.ContainerLog) (*port.LogLine, error) {
	var data struct {
		Log    string `json:"log"`
		Stream string `json:"stream"` // "stdout" or "stderr"
	}

	err := json.Unmarshal(row.Data, &data)
	if err != nil {
		return nil, err
	}

	if !row.Ts.Valid || !row.ID.Valid {
		return nil, errors.New("invalid row data")
	}

	return &port.LogLine{
		ID:        row.ID.Int64,
		Timestamp: row.Ts.Time.Unix(),
		IsError:   data.Stream == "stderr",
		Body:      strings.TrimSuffix(data.Log, "\n"),
	}, nil
}

// tryLockRestart はホスト単位の Restart ロックを取る. 既に他の Restart が保持していれば
// false を返す. 停止〜新コンテナ起動〜connect_string 書き込みは非アトミックなので、
// 並行実行させるとコンテナが 2 つ作られて片方が孤児になる.
//
// hosts.status による CAS は docker event watcher が再起動途中にも status を書き換えるため
// 使わない. コントローラは単一プロセスで動く前提で、プロセス内のロックで足りる.
func (h *HeadlessHostRepository) tryLockRestart(id string) (func(), bool) {
	h.restartingMu.Lock()
	defer h.restartingMu.Unlock()

	if _, busy := h.restarting[id]; busy {
		return nil, false
	}

	h.restarting[id] = struct{}{}

	return func() {
		h.restartingMu.Lock()
		defer h.restartingMu.Unlock()

		delete(h.restarting, id)
	}, true
}

func (h *HeadlessHostRepository) getConnector(connector_type string) (hostconnector.HostConnector, error) {
	switch port.HostConnectorType(connector_type) {
	case port.HostConnectorType_DOCKER:
		return h.connector, nil
	default:
		return nil, errors.New("unsupported connector type: " + connector_type)
	}
}

func (h *HeadlessHostRepository) fetchHostInfo(ctx context.Context, host *entity.HeadlessHost, client headlessv1.HeadlessControlServiceClient) error {
	var (
		wg                              sync.WaitGroup
		aboutErr, accountErr, statusErr error
		info                            *headlessv1.GetAboutResponse
		accountInfo                     *headlessv1.GetAccountInfoResponse
		status                          *headlessv1.GetStatusResponse
	)

	wg.Add(3) //nolint:mnd // 3 goroutines for parallel fetch

	go func() {
		defer wg.Done()

		info, aboutErr = client.GetAbout(ctx, &headlessv1.GetAboutRequest{})
	}()

	go func() {
		defer wg.Done()

		accountInfo, accountErr = client.GetAccountInfo(ctx, &headlessv1.GetAccountInfoRequest{})
	}()

	go func() {
		defer wg.Done()
		// TODO: ライフタイムが全く別物なのでentityから外す
		status, statusErr = client.GetStatus(ctx, &headlessv1.GetStatusRequest{})
	}()

	wg.Wait()

	if aboutErr != nil {
		return errors.Wrap(aboutErr, 0)
	}

	host.ResoniteVersion = info.GetResoniteVersion()
	host.AppVersion = info.GetAppVersion()

	if accountErr != nil {
		return errors.Wrap(accountErr, 0)
	}

	host.AccountId = accountInfo.GetUserId()
	host.AccountName = accountInfo.GetDisplayName()

	if statusErr != nil {
		return errors.Wrap(statusErr, 0)
	}

	host.Fps = status.GetFps()

	return nil
}

func (h *HeadlessHostRepository) dbToEntity(ctx context.Context, dbHost *db.Host, fetchOptions port.HeadlessHostFetchOptions) (*entity.HeadlessHost, error) {
	// Use DB status directly (EventWatcher keeps it up to date)
	status := entity.HeadlessHostStatus(dbHost.Status)

	host := &entity.HeadlessHost{
		ID:               dbHost.ID,
		Name:             dbHost.Name,
		AccountId:        dbHost.AccountID,
		Status:           status,
		AutoUpdatePolicy: entity.HostAutoUpdatePolicy(dbHost.AutoUpdatePolicy),
		InstanceId:       dbHost.InstanceCount,
		GroupID:          dbHost.GroupID,
		CreatedBy:        ptrFromText(dbHost.CreatedBy),
	}
	if dbHost.Memo.Valid {
		host.Memo = dbHost.Memo.String
	}

	// Only fetch live data if running
	if status == entity.HeadlessHostStatus_RUNNING {
		connector, err := h.getConnector(dbHost.ConnectorType)
		if err != nil {
			return nil, errors.Wrap(err, 0)
		}

		conn, err := connector.GetRpcClient(ctx, hostconnector.HostConnectString(dbHost.ConnectString))
		if err != nil {
			// RPC connection failed - EventWatcher will update status if container actually crashed
			slog.Warn("Failed to connect to running host RPC", "hostID", dbHost.ID, "error", err)
		} else {
			err = h.fetchHostInfo(ctx, host, conn)
			if err == nil {
				startupConfig, err := conn.GetStartupConfigToRestore(ctx, &headlessv1.GetStartupConfigToRestoreRequest{
					IncludeStartWorlds: fetchOptions.IncludeStartWorlds,
				})
				if err == nil {
					host.HostSettings = *converter.HeadlessHostSettingsProtoToEntity(startupConfig.GetStartupConfig())
				}
			}
		}
	} else {
		// Load settings from DB for non-running hosts
		if dbHost.LastStartupConfig != nil {
			parsed := &headlessv1.StartupConfig{}

			err := protojson.Unmarshal(dbHost.LastStartupConfig, parsed)
			if err != nil {
				return nil, errors.Wrap(err, 0)
			}

			host.HostSettings = *converter.HeadlessHostSettingsProtoToEntity(parsed)
		}

		account, err := h.q.GetHeadlessAccount(ctx, db.GetHeadlessAccountParams{
			GroupID:    dbHost.GroupID,
			ResoniteID: dbHost.AccountID,
		})
		if err == nil {
			host.AccountName = account.LastDisplayName.String
		}
	}

	return host, nil
}
