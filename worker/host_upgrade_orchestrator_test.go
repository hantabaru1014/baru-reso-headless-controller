package worker

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hantabaru1014/baru-reso-headless-controller/config"
	"github.com/hantabaru1014/baru-reso-headless-controller/domain"
	"github.com/hantabaru1014/baru-reso-headless-controller/domain/entity"
	headlessv1 "github.com/hantabaru1014/baru-reso-headless-controller/pbgen/headless/v1"
	"github.com/hantabaru1014/baru-reso-headless-controller/usecase"
	"github.com/hantabaru1014/baru-reso-headless-controller/usecase/port"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// orchestratorHostRepo is a port.HeadlessHostRepository fake covering only
// the methods the orchestrator exercises.
type orchestratorHostRepo struct {
	port.HeadlessHostRepository

	mu          sync.Mutex
	hosts       map[string]*entity.HeadlessHost
	listErr     error
	restarts    map[string][]port.HeadlessHostStartParams
	restartErrs map[string][]error // pop one per call
	clients     map[string]headlessv1.HeadlessControlServiceClient
	// onRestart runs at the start of Restart (outside mu) to simulate
	// work that happens while a restart is in flight.
	onRestart func(id string)
}

func newOrchestratorHostRepo() *orchestratorHostRepo {
	return &orchestratorHostRepo{
		hosts:       make(map[string]*entity.HeadlessHost),
		restarts:    make(map[string][]port.HeadlessHostStartParams),
		restartErrs: make(map[string][]error),
		clients:     make(map[string]headlessv1.HeadlessControlServiceClient),
	}
}

func (r *orchestratorHostRepo) ListAll(_ context.Context, _ port.HeadlessHostFetchOptions) (entity.HeadlessHostList, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.listErr != nil {
		return nil, r.listErr
	}

	out := make(entity.HeadlessHostList, 0, len(r.hosts))
	for _, h := range r.hosts {
		out = append(out, h)
	}

	return out, nil
}

func (r *orchestratorHostRepo) Find(_ context.Context, id string, _ port.HeadlessHostFetchOptions) (*entity.HeadlessHost, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	h, ok := r.hosts[id]
	if !ok {
		return nil, errors.New("not found: " + id)
	}

	return h, nil
}

func (r *orchestratorHostRepo) Restart(_ context.Context, id string, params port.HeadlessHostStartParams, _ int) error {
	r.mu.Lock()
	hook := r.onRestart
	r.mu.Unlock()

	if hook != nil {
		hook(id)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if queued := r.restartErrs[id]; len(queued) > 0 {
		err := queued[0]
		r.restartErrs[id] = queued[1:]

		if err != nil {
			return err
		}
	}

	r.restarts[id] = append(r.restarts[id], params)

	if h, ok := r.hosts[id]; ok {
		h.AppVersion = params.ContainerImageTag
	}

	return nil
}

func (r *orchestratorHostRepo) GetRpcClient(_ context.Context, id string) (headlessv1.HeadlessControlServiceClient, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	c, ok := r.clients[id]
	if !ok {
		return nil, errors.New("no client for host: " + id)
	}

	return c, nil
}

func (r *orchestratorHostRepo) restartCount(hostID string) int { //nolint:unparam // tests exercise a single host id
	r.mu.Lock()
	defer r.mu.Unlock()

	return len(r.restarts[hostID])
}

func (r *orchestratorHostRepo) lastRestartParams(hostID string) (port.HeadlessHostStartParams, bool) { //nolint:unparam // tests use a single host id today; helper kept general for future use
	r.mu.Lock()
	defer r.mu.Unlock()

	calls := r.restarts[hostID]
	if len(calls) == 0 {
		return port.HeadlessHostStartParams{}, false
	}

	return calls[len(calls)-1], true
}

// orchestratorSessionRepo implements ListByStatus and Upsert.
type orchestratorSessionRepo struct {
	port.SessionRepository

	mu       sync.Mutex
	sessions []*entity.Session
	upserts  atomic.Int32
}

func (r *orchestratorSessionRepo) ListByStatus(_ context.Context, status entity.SessionStatus) (entity.SessionList, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := make(entity.SessionList, 0)

	for _, s := range r.sessions {
		if s.Status == status {
			out = append(out, s)
		}
	}

	return out, nil
}

func (r *orchestratorSessionRepo) Upsert(_ context.Context, s *entity.Session) error {
	r.upserts.Add(1)

	r.mu.Lock()
	defer r.mu.Unlock()

	for i, existing := range r.sessions {
		if existing.ID == s.ID {
			r.sessions[i] = s

			return nil
		}
	}

	r.sessions = append(r.sessions, s)

	return nil
}

type fakeAccountFetcher struct{}

func (fakeAccountFetcher) GetHeadlessAccount(_ context.Context, groupID, id string) (*entity.HeadlessAccount, error) {
	return &entity.HeadlessAccount{ResoniteID: id, Credential: "cred", Password: "pw", GroupID: groupID}, nil
}

// stubRPCClient is a tiny HeadlessControlServiceClient covering the RPCs
// the orchestrator uses: GetStartupConfigToRestore (snapshot at enroll),
// ListSessions (cache seed) and GetSession (cache fallback /
// verification).
type stubRPCClient struct {
	headlessv1.HeadlessControlServiceClient

	mu          sync.Mutex
	users       map[string]int32 // sessionID -> users count
	sessionList []*headlessv1.Session
	startupCfg  *headlessv1.StartupConfig
	startupErr  error
	getCalls    int
	listCalls   int
}

func newStubRPCClient() *stubRPCClient {
	return &stubRPCClient{
		users:      make(map[string]int32),
		startupCfg: &headlessv1.StartupConfig{},
	}
}

func (c *stubRPCClient) GetSession(_ context.Context, in *headlessv1.GetSessionRequest, _ ...grpc.CallOption) (*headlessv1.GetSessionResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.getCalls++

	return &headlessv1.GetSessionResponse{
		Session: &headlessv1.Session{
			Id:         in.GetSessionId(),
			UsersCount: c.users[in.GetSessionId()],
		},
	}, nil
}

func (c *stubRPCClient) GetStartupConfigToRestore(_ context.Context, _ *headlessv1.GetStartupConfigToRestoreRequest, _ ...grpc.CallOption) (*headlessv1.GetStartupConfigToRestoreResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.startupErr != nil {
		return nil, c.startupErr
	}

	return &headlessv1.GetStartupConfigToRestoreResponse{StartupConfig: c.startupCfg}, nil
}

func (c *stubRPCClient) ListSessions(_ context.Context, _ *headlessv1.ListSessionsRequest, _ ...grpc.CallOption) (*headlessv1.ListSessionsResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.listCalls++

	return &headlessv1.ListSessionsResponse{Sessions: append([]*headlessv1.Session(nil), c.sessionList...)}, nil
}

func (c *stubRPCClient) setListedSessions(sessions ...*headlessv1.Session) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.sessionList = sessions
}

func (c *stubRPCClient) setStartupConfig(cfg *headlessv1.StartupConfig) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.startupCfg = cfg
}

func (c *stubRPCClient) setStartupErr(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.startupErr = err
}

func (c *stubRPCClient) setUsers(sessionID string, n int32) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.users[sessionID] = n
}

// stubSessionStopper records every StopSession invocation and lets tests
// fail them on demand.
type stubSessionStopper struct {
	mu      sync.Mutex
	stopped []string
	err     error
}

func (s *stubSessionStopper) StopSession(_ context.Context, sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.err != nil {
		return s.err
	}

	s.stopped = append(s.stopped, sessionID)

	return nil
}

func (s *stubSessionStopper) stoppedIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]string(nil), s.stopped...)
}

// orchestratorTestEnv bundles the wiring for a single test.
type orchestratorTestEnv struct {
	orch     *HostUpgradeOrchestrator
	hostRepo *orchestratorHostRepo
	sessRepo *orchestratorSessionRepo
	client   *stubRPCClient
	stopper  *stubSessionStopper
	resolver *fakeReleaseResolver
}

func newOrchestratorTestEnv(_ *testing.T) *orchestratorTestEnv {
	hr := newOrchestratorHostRepo()
	sr := &orchestratorSessionRepo{}
	c := newStubRPCClient()
	stop := &stubSessionStopper{}
	rr := &fakeReleaseResolver{}

	// Long interval so the background ticker doesn't race with tests
	// that drive reconcile/OnNewImage synchronously.
	o := NewHostUpgradeOrchestrator(hr, sr, fakeAccountFetcher{}, rr, &config.WorkerConfig{
		UpgradeCheckInterval: time.Hour,
	})
	o.SetSessionStopper(stop)

	return &orchestratorTestEnv{
		orch:     o,
		hostRepo: hr,
		sessRepo: sr,
		client:   c,
		stopper:  stop,
		resolver: rr,
	}
}

// notifyLatest drives the OnNewImage path synchronously for an image
// that is also the current latest release (the normal "new version
// built" path).
func (e *orchestratorTestEnv) notifyLatest(t *testing.T, image *port.ContainerImage) {
	t.Helper()

	e.resolver.set(image.Tag, nil)
	e.orch.markPending(image)
	e.orch.handleNewImage(t.Context(), image)
}

func (e *orchestratorTestEnv) pendingImage() *port.ContainerImage {
	e.orch.mu.Lock()
	defer e.orch.mu.Unlock()

	return e.orch.pendingImage
}

// fakeReleaseResolver answers ResolveForStart("latestRelease") with a
// configurable tag / error.
type fakeReleaseResolver struct {
	mu     sync.Mutex
	latest string
	err    error
}

func (r *fakeReleaseResolver) ResolveForStart(_ context.Context, tagInput string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if tagInput != latestReleaseTagInput {
		return "", errors.New("unexpected tag input: " + tagInput)
	}

	if r.err != nil {
		return "", r.err
	}

	return r.latest, nil
}

func (r *fakeReleaseResolver) set(latest string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.latest = latest
	r.err = err
}

func (e *orchestratorTestEnv) addRunningHost(id, appVersion string, policy entity.HostAutoUpdatePolicy) {
	e.hostRepo.mu.Lock()
	defer e.hostRepo.mu.Unlock()

	e.hostRepo.hosts[id] = &entity.HeadlessHost{
		ID:               id,
		Name:             "host-" + id,
		AccountId:        "U-" + id,
		Status:           entity.HeadlessHostStatus_RUNNING,
		AppVersion:       appVersion,
		ResoniteVersion:  "2026.1.1",
		AutoUpdatePolicy: policy,
	}
	e.hostRepo.clients[id] = e.client
}

func (e *orchestratorTestEnv) addSession(id, hostID string) { //nolint:unparam // tests use a single host id today; helper kept general for future use
	e.sessRepo.mu.Lock()
	defer e.sessRepo.mu.Unlock()

	e.sessRepo.sessions = append(e.sessRepo.sessions, &entity.Session{
		ID:                id,
		Status:            entity.SessionStatus_RUNNING,
		HostID:            hostID,
		StartupParameters: &headlessv1.WorldStartupParameters{},
	})
}

func newImage(tag, appVersion string, isPrerelease bool) *port.ContainerImage {
	return &port.ContainerImage{
		Tag:             tag,
		AppVersion:      appVersion,
		ResoniteVersion: "2026.1.1",
		IsPreRelease:    isPrerelease,
	}
}

// --- discovery / enrollment ---------------------------------------------

func TestOrchestrator_OnNewImage_EnrollsRunningOptInHost(t *testing.T) {
	t.Parallel()

	env := newOrchestratorTestEnv(t)
	env.addRunningHost("h1", "v1.0.0", entity.HostAutoUpdatePolicy_USERS_EMPTY)
	// Live session blocks immediate restart so we can assert enrolment.
	env.addSession("s1", "h1")
	env.client.setUsers("s1", 3)
	env.client.setListedSessions(&headlessv1.Session{Id: "s1", UsersCount: 3})

	env.notifyLatest(t, newImage("v2.0.0", "v2.0.0", false))

	assert.True(t, env.orch.IsHostDraining("h1"))
}

func TestOrchestrator_OnNewImage_IgnoresHostsWithoutOptIn(t *testing.T) {
	t.Parallel()

	env := newOrchestratorTestEnv(t)
	env.addRunningHost("h1", "v1.0.0", entity.HostAutoUpdatePolicy_NEVER)
	env.addRunningHost("h2", "v1.0.0", entity.HostAutoUpdatePolicy_UNSPECIFIED)
	env.client.setListedSessions()

	env.notifyLatest(t, newImage("v2.0.0", "v2.0.0", false))

	assert.False(t, env.orch.IsHostDraining("h1"))
	assert.False(t, env.orch.IsHostDraining("h2"))
}

func TestOrchestrator_OnNewImage_IgnoresUpToDateHosts(t *testing.T) {
	t.Parallel()

	env := newOrchestratorTestEnv(t)
	env.addRunningHost("h1", "v2.0.0", entity.HostAutoUpdatePolicy_USERS_EMPTY)

	env.notifyLatest(t, newImage("v2.0.0", "v2.0.0", false))

	assert.False(t, env.orch.IsHostDraining("h1"))
}

func TestOrchestrator_OnNewImage_IgnoresPrereleaseTags(t *testing.T) {
	t.Parallel()

	env := newOrchestratorTestEnv(t)
	env.addRunningHost("h1", "v1.0.0", entity.HostAutoUpdatePolicy_USERS_EMPTY)

	env.notifyLatest(t, newImage("v2.0.0-pre", "v2.0.0-pre", true))

	assert.False(t, env.orch.IsHostDraining("h1"))
}

// 新版 (v3) と builder AppVersion bump が同時に来ると、旧版 (v2) の再ビルドが
// 先に完了して通知されうる. 最新ではない image でホストを再起動してはいけない.
func TestOrchestrator_OnNewImage_IgnoresNonLatestImage(t *testing.T) {
	t.Parallel()

	env := newOrchestratorTestEnv(t)
	env.addRunningHost("h1", "v1.0.0", entity.HostAutoUpdatePolicy_USERS_EMPTY)
	env.client.setListedSessions()

	env.resolver.set("v3.0.0", nil)
	env.orch.handleNewImage(t.Context(), newImage("v2.0.0", "v2.0.0", false))

	assert.False(t, env.orch.IsHostDraining("h1"))
	assert.Equal(t, 0, env.hostRepo.restartCount("h1"))
}

func TestOrchestrator_OnNewImage_IgnoresWhileLatestIsUnbuilt(t *testing.T) {
	t.Parallel()

	env := newOrchestratorTestEnv(t)
	env.addRunningHost("h1", "v1.0.0", entity.HostAutoUpdatePolicy_USERS_EMPTY)
	env.client.setListedSessions()

	img := newImage("v2.0.0", "v2.0.0", false)

	env.resolver.set("", &usecase.NotBuiltError{ManifestID: "m3", Branch: entity.ResoniteVersionBranch_Headless})
	env.orch.markPending(img)
	env.orch.handleNewImage(t.Context(), img)

	assert.False(t, env.orch.IsHostDraining("h1"))
	assert.Equal(t, 0, env.hostRepo.restartCount("h1"))
	assert.Nil(t, env.pendingImage(), "the latest version's own build will notify; nothing to retry")
}

func TestOrchestrator_OnNewImage_RetargetsDrainingHostToNewerImage(t *testing.T) {
	t.Parallel()

	env := newOrchestratorTestEnv(t)
	env.addRunningHost("h1", "v1.0.0", entity.HostAutoUpdatePolicy_USERS_EMPTY)
	env.addSession("s1", "h1")
	env.client.setUsers("s1", 2)
	env.client.setListedSessions(&headlessv1.Session{Id: "s1", UsersCount: 2})

	env.notifyLatest(t, newImage("v2.0.0", "v2.0.0", false))
	require.True(t, env.orch.IsHostDraining("h1"))

	env.notifyLatest(t, newImage("v3.0.0", "v3.0.0", false))

	// 最後のユーザーが抜けたら新しいほうのタグで再起動する.
	env.client.setUsers("s1", 0)

	for range 2 {
		env.orch.HandleHostEvent(t.Context(), "h1", &headlessv1.HostEvent{
			Payload: &headlessv1.HostEvent_UserLeftSession{
				UserLeftSession: &headlessv1.UserLeftSession{SessionId: "s1"},
			},
		})
	}

	last, ok := env.hostRepo.lastRestartParams("h1")
	require.True(t, ok)
	assert.Equal(t, "v3.0.0", last.ContainerImageTag)
	assert.Equal(t, 1, env.hostRepo.restartCount("h1"))
}

// docker / DB の一時的な失敗で latest を解決できなかった通知は捨てずに tick で再試行する.
func TestOrchestrator_OnNewImage_RetriesWhenLatestLookupFails(t *testing.T) {
	t.Parallel()

	env := newOrchestratorTestEnv(t)
	env.addRunningHost("h1", "v1.0.0", entity.HostAutoUpdatePolicy_USERS_EMPTY)
	env.client.setListedSessions()

	img := newImage("v2.0.0", "v2.0.0", false)

	env.resolver.set("", errors.New("list local image tags: docker daemon unavailable"))
	env.orch.markPending(img)
	env.orch.handleNewImage(t.Context(), img)

	assert.Equal(t, 0, env.hostRepo.restartCount("h1"))
	require.NotNil(t, env.pendingImage())

	env.resolver.set("v2.0.0", nil)
	env.orch.retryPendingImage(t.Context())

	last, ok := env.hostRepo.lastRestartParams("h1")
	require.True(t, ok)
	assert.Equal(t, "v2.0.0", last.ContainerImageTag)
	assert.Nil(t, env.pendingImage())
}

// 再起動中に新しい image が来た場合、再起動完了後も drain を続けて新しいほうへ再起動し直す.
func TestOrchestrator_RetargetDuringRestartKeepsHostDraining(t *testing.T) {
	t.Parallel()

	env := newOrchestratorTestEnv(t)
	env.addRunningHost("h1", "v1.0.0", entity.HostAutoUpdatePolicy_USERS_EMPTY)
	env.addSession("s1", "h1")
	env.client.setUsers("s1", 1)
	env.client.setListedSessions(&headlessv1.Session{Id: "s1", UsersCount: 1})

	env.notifyLatest(t, newImage("v2.0.0", "v2.0.0", false))
	require.True(t, env.orch.IsHostDraining("h1"))

	var once sync.Once

	env.hostRepo.mu.Lock()
	env.hostRepo.onRestart = func(string) {
		once.Do(func() { env.notifyLatest(t, newImage("v3.0.0", "v3.0.0", false)) })
	}
	env.hostRepo.mu.Unlock()

	env.client.setUsers("s1", 0)
	env.orch.HandleHostEvent(t.Context(), "h1", &headlessv1.HostEvent{
		Payload: &headlessv1.HostEvent_UserLeftSession{
			UserLeftSession: &headlessv1.UserLeftSession{SessionId: "s1"},
		},
	})

	last, ok := env.hostRepo.lastRestartParams("h1")
	require.True(t, ok)
	require.Equal(t, "v2.0.0", last.ContainerImageTag, "the in-flight restart still uses the tag it started with")
	require.True(t, env.orch.IsHostDraining("h1"), "the host must keep draining towards the newer tag")

	env.orch.reconcileAllDraining(t.Context())

	last, ok = env.hostRepo.lastRestartParams("h1")
	require.True(t, ok)
	assert.Equal(t, "v3.0.0", last.ContainerImageTag)
	assert.Equal(t, 2, env.hostRepo.restartCount("h1"))
	assert.False(t, env.orch.IsHostDraining("h1"))
}

// --- snapshot at enroll ------------------------------------------------

func TestOrchestrator_EnrollSnapshotsStartupConfigBeforeStop(t *testing.T) {
	t.Parallel()

	env := newOrchestratorTestEnv(t)
	env.addRunningHost("h1", "v1.0.0", entity.HostAutoUpdatePolicy_USERS_EMPTY)

	// The orchestrator pulls start_worlds DIRECTLY from the host's RPC
	// (GetStartupConfigToRestore) at enroll time — NOT from
	// hostRepo.Find's HostSettings field, because that path silently
	// zero-values the field on RPC failure. Configure the RPC stub
	// with the start_worlds we expect to survive the upgrade.
	env.client.setStartupConfig(&headlessv1.StartupConfig{
		StartWorlds: []*headlessv1.WorldStartupParameters{
			{Name: new("preserved-world")},
		},
	})

	env.addSession("s1", "h1")
	env.client.setUsers("s1", 0)
	env.client.setListedSessions(&headlessv1.Session{Id: "s1", UsersCount: 0})

	env.notifyLatest(t, newImage("v2.0.0", "v2.0.0", false))

	// Restart should fire (session was empty) using the snapshotted
	// start_worlds.
	require.Equal(t, 1, env.hostRepo.restartCount("h1"))

	last, ok := env.hostRepo.lastRestartParams("h1")
	require.True(t, ok)

	require.Len(t, last.StartupConfig.GetStartWorlds(), 1,
		"start_worlds captured at enroll time must be preserved across restart")
	assert.Equal(t, "preserved-world", last.StartupConfig.GetStartWorlds()[0].GetName())
}

// TestOrchestrator_EnrollSkipsWhenStartupConfigFetchFails verifies the
// contract that GetStartupConfigToRestore failures must abort enroll
// instead of producing an empty-start_worlds snapshot. The notification
// stays pending and the periodic tick retries the host.
func TestOrchestrator_EnrollSkipsWhenStartupConfigFetchFails(t *testing.T) {
	t.Parallel()

	env := newOrchestratorTestEnv(t)
	env.addRunningHost("h1", "v1.0.0", entity.HostAutoUpdatePolicy_USERS_EMPTY)
	env.client.setStartupErr(errors.New("RPC: container deadlocked"))

	env.notifyLatest(t, newImage("v2.0.0", "v2.0.0", false))

	assert.False(t, env.orch.IsHostDraining("h1"),
		"GetStartupConfigToRestore failure must NOT enroll the host with a bad snapshot")
	assert.Equal(t, 0, env.hostRepo.restartCount("h1"),
		"a failed enroll must not trigger a restart")
	require.NotNil(t, env.pendingImage(), "a deferred enroll must keep the notification pending")

	env.client.setStartupErr(nil)
	env.orch.retryPendingImage(t.Context())

	assert.Equal(t, 1, env.hostRepo.restartCount("h1"), "the tick retry must enroll and restart the host")
	assert.Nil(t, env.pendingImage())
}

func TestOrchestrator_RestartUsesLatestTagAndPolicy(t *testing.T) {
	t.Parallel()

	env := newOrchestratorTestEnv(t)
	env.addRunningHost("h1", "v1.0.0", entity.HostAutoUpdatePolicy_USERS_EMPTY)
	env.client.setListedSessions()

	env.notifyLatest(t, newImage("v2.0.0", "v2.0.0", false))

	last, ok := env.hostRepo.lastRestartParams("h1")
	require.True(t, ok)
	assert.Equal(t, "v2.0.0", last.ContainerImageTag, "restart must use the newest tag")
	assert.Equal(t, entity.HostAutoUpdatePolicy_USERS_EMPTY, last.AutoUpdatePolicy,
		"restart must preserve the AutoUpdatePolicy so future upgrades continue working")
}

// --- session stopping + restart -----------------------------------------

func TestOrchestrator_RestartsHostWhenSessionsAreEmpty(t *testing.T) {
	t.Parallel()

	env := newOrchestratorTestEnv(t)
	env.addRunningHost("h1", "v1.0.0", entity.HostAutoUpdatePolicy_USERS_EMPTY)
	env.addSession("s1", "h1")
	env.client.setUsers("s1", 0)
	env.client.setListedSessions(&headlessv1.Session{Id: "s1", UsersCount: 0})

	env.notifyLatest(t, newImage("v2.0.0", "v2.0.0", false))

	assert.Equal(t, []string{"s1"}, env.stopper.stoppedIDs(),
		"empty session should be stopped via SessionStopper")
	assert.Equal(t, 1, env.hostRepo.restartCount("h1"))
	assert.False(t, env.orch.IsHostDraining("h1"))
}

func TestOrchestrator_DoesNotRestartWhileUsersPresent(t *testing.T) {
	t.Parallel()

	env := newOrchestratorTestEnv(t)
	env.addRunningHost("h1", "v1.0.0", entity.HostAutoUpdatePolicy_USERS_EMPTY)
	env.addSession("s1", "h1")
	env.client.setUsers("s1", 3)
	env.client.setListedSessions(&headlessv1.Session{Id: "s1", UsersCount: 3})

	env.notifyLatest(t, newImage("v2.0.0", "v2.0.0", false))

	assert.Empty(t, env.stopper.stoppedIDs(), "session with users must not be stopped")
	assert.Equal(t, 0, env.hostRepo.restartCount("h1"), "host with users must not be restarted")
	assert.True(t, env.orch.IsHostDraining("h1"), "host should remain in drain set")
}

func TestOrchestrator_UserLeftEventTriggersRestartWhenLastUserLeaves(t *testing.T) {
	t.Parallel()

	env := newOrchestratorTestEnv(t)
	env.addRunningHost("h1", "v1.0.0", entity.HostAutoUpdatePolicy_USERS_EMPTY)
	env.addSession("s1", "h1")
	env.client.setUsers("s1", 1)
	env.client.setListedSessions(&headlessv1.Session{Id: "s1", UsersCount: 1})

	env.notifyLatest(t, newImage("v2.0.0", "v2.0.0", false))
	require.True(t, env.orch.IsHostDraining("h1"))
	require.Equal(t, 0, env.hostRepo.restartCount("h1"))

	// Last user leaves — the event handler must immediately reconcile.
	env.client.setUsers("s1", 0)
	env.orch.HandleHostEvent(t.Context(), "h1", &headlessv1.HostEvent{
		Payload: &headlessv1.HostEvent_UserLeftSession{
			UserLeftSession: &headlessv1.UserLeftSession{SessionId: "s1"},
		},
	})

	assert.Equal(t, []string{"s1"}, env.stopper.stoppedIDs())
	assert.Equal(t, 1, env.hostRepo.restartCount("h1"))
	assert.False(t, env.orch.IsHostDraining("h1"))
}

// --- cold-start cache race ---------------------------------------------

func TestOrchestrator_StaleCacheZeroIsRPCVerifiedBeforeStop(t *testing.T) {
	t.Parallel()

	env := newOrchestratorTestEnv(t)
	env.addRunningHost("h1", "v1.0.0", entity.HostAutoUpdatePolicy_USERS_EMPTY)
	env.addSession("s1", "h1")

	// Simulate a controller-restart race: a UserLeftSession event came
	// through without its prior UserJoinedSession (the checkpoint sat
	// between them), so the bump clamped to 0 in the cache. This is
	// before any enrolment / RPC-seed so the stale value persists.
	env.orch.HandleHostEvent(t.Context(), "h1", &headlessv1.HostEvent{
		Payload: &headlessv1.HostEvent_UserLeftSession{
			UserLeftSession: &headlessv1.UserLeftSession{SessionId: "s1"},
		},
	})

	// Reality: the session actually has 4 users. The RPC seed at
	// enroll time should replace the stale 0 with the truth, AND the
	// userCountForSession path also RPC-verifies on cached zeroes for
	// belt-and-braces.
	env.client.setUsers("s1", 4)
	env.client.setListedSessions(&headlessv1.Session{Id: "s1", UsersCount: 4})

	env.notifyLatest(t, newImage("v2.0.0", "v2.0.0", false))

	assert.Empty(t, env.stopper.stoppedIDs(),
		"orchestrator must NOT stop a session whose true user count is non-zero")
	assert.Equal(t, 0, env.hostRepo.restartCount("h1"))
	assert.True(t, env.orch.IsHostDraining("h1"))
}

func TestOrchestrator_EnrollSeedsCacheFromRPC(t *testing.T) {
	t.Parallel()

	env := newOrchestratorTestEnv(t)
	env.addRunningHost("h1", "v1.0.0", entity.HostAutoUpdatePolicy_USERS_EMPTY)

	// Park a session with users present so the reconcile triggered at
	// the end of enroll doesn't restart-and-wipe the host's cache
	// before we can inspect it.
	env.addSession("s1", "h1")
	env.addSession("s2", "h1")
	env.client.setUsers("s1", 2)
	env.client.setUsers("s2", 1)
	env.client.setListedSessions(
		&headlessv1.Session{Id: "s1", UsersCount: 2},
		&headlessv1.Session{Id: "s2", UsersCount: 1},
	)

	env.notifyLatest(t, newImage("v2.0.0", "v2.0.0", false))

	env.client.mu.Lock()
	calls := env.client.listCalls
	env.client.mu.Unlock()

	assert.GreaterOrEqual(t, calls, 1, "enroll must call ListSessions to seed the cache")

	env.orch.mu.Lock()
	host := env.orch.sessionUsers["h1"]
	env.orch.mu.Unlock()

	require.NotNil(t, host, "host cache must exist after enroll seed")
	assert.Equal(t, int32(2), host["s1"])
	assert.Equal(t, int32(1), host["s2"])
}

// --- HandleHostEventStreamReset ----------------------------------------

func TestOrchestrator_StreamResetClearsOnlyAffectedHostsCache(t *testing.T) {
	t.Parallel()

	env := newOrchestratorTestEnv(t)
	// Seed cache for two unrelated hosts via UserJoined events.
	env.orch.HandleHostEvent(t.Context(), "host-a", &headlessv1.HostEvent{
		Payload: &headlessv1.HostEvent_UserJoinedSession{
			UserJoinedSession: &headlessv1.UserJoinedSession{SessionId: "sa"},
		},
	})
	env.orch.HandleHostEvent(t.Context(), "host-b", &headlessv1.HostEvent{
		Payload: &headlessv1.HostEvent_UserJoinedSession{
			UserJoinedSession: &headlessv1.UserJoinedSession{SessionId: "sb"},
		},
	})

	env.orch.HandleHostEventStreamReset(t.Context(), "host-a")

	env.orch.mu.Lock()
	_, hadA := env.orch.sessionUsers["host-a"]
	_, hadB := env.orch.sessionUsers["host-b"]
	env.orch.mu.Unlock()

	assert.False(t, hadA, "host-a's cache must be cleared on reset")
	assert.True(t, hadB, "host-b's cache must NOT be affected by host-a's reset")
}

// --- restart retry abort -----------------------------------------------

func TestOrchestrator_AbortsRestartAfterRepeatedFailures(t *testing.T) {
	t.Parallel()

	env := newOrchestratorTestEnv(t)
	env.addRunningHost("h1", "v1.0.0", entity.HostAutoUpdatePolicy_USERS_EMPTY)
	env.client.setListedSessions() // no sessions → reconcile goes straight to restart

	// Queue up enough failures to trip the abort limit (5).
	env.hostRepo.mu.Lock()

	for range 6 {
		env.hostRepo.restartErrs["h1"] = append(env.hostRepo.restartErrs["h1"], errors.New("docker daemon angry"))
	}

	env.hostRepo.mu.Unlock()

	// First OnNewImage enrols + tries once.
	env.notifyLatest(t, newImage("v2.0.0", "v2.0.0", false))

	// Drive 4 more reconciles via the periodic path.
	for range 4 {
		env.orch.reconcileAllDraining(t.Context())
	}

	assert.False(t, env.orch.IsHostDraining("h1"), "host should have been dropped after exhausting attempts")
	assert.Equal(t, 0, env.hostRepo.restartCount("h1"), "all restarts failed; count must remain 0")
}

// A restart that collides with another caller's in-flight Restart is not
// the host's fault: it must not count towards maxRestartAttempts, and the
// host must stay draining so a later reconcile restarts it.
func TestOrchestrator_RestartConflictIsNotCountedAsFailure(t *testing.T) {
	t.Parallel()

	env := newOrchestratorTestEnv(t)
	env.addRunningHost("h1", "v1.0.0", entity.HostAutoUpdatePolicy_USERS_EMPTY)
	env.client.setListedSessions() // no sessions → reconcile goes straight to restart

	conflicts := env.orch.maxRestartAttempts + 1

	env.hostRepo.mu.Lock()

	for range conflicts {
		env.hostRepo.restartErrs["h1"] = append(env.hostRepo.restartErrs["h1"],
			fmt.Errorf("headless host h1: %w", domain.ErrHostRestartInProgress))
	}

	env.hostRepo.mu.Unlock()

	// OnNewImage enrols + hits the first conflict.
	env.notifyLatest(t, newImage("v2.0.0", "v2.0.0", false))

	for range conflicts - 1 {
		env.orch.reconcileAllDraining(t.Context())
	}

	require.True(t, env.orch.IsHostDraining("h1"), "conflicts must not exhaust the restart attempts")
	assert.Equal(t, 0, env.hostRepo.restartCount("h1"))

	env.orch.mu.Lock()
	attempts := env.orch.drainTargets["h1"].attempts
	env.orch.mu.Unlock()
	assert.Equal(t, 0, attempts, "conflicts must not be recorded as restart failures")

	// The other restart has finished; the next reconcile performs the upgrade.
	env.orch.reconcileAllDraining(t.Context())

	assert.Equal(t, 1, env.hostRepo.restartCount("h1"))
	assert.False(t, env.orch.IsHostDraining("h1"))
}

// --- SessionStopper integration -----------------------------------------

func TestOrchestrator_DelegatesStopThroughSessionStopper(t *testing.T) {
	t.Parallel()

	env := newOrchestratorTestEnv(t)
	env.addRunningHost("h1", "v1.0.0", entity.HostAutoUpdatePolicy_USERS_EMPTY)
	env.addSession("s1", "h1")
	env.client.setUsers("s1", 0)
	env.client.setListedSessions(&headlessv1.Session{Id: "s1", UsersCount: 0})

	env.notifyLatest(t, newImage("v2.0.0", "v2.0.0", false))

	assert.Equal(t, []string{"s1"}, env.stopper.stoppedIDs(),
		"orchestrator must route session stop through the wired SessionStopper")
}

func TestOrchestrator_StopFailureLeavesHostDraining(t *testing.T) {
	t.Parallel()

	env := newOrchestratorTestEnv(t)
	env.addRunningHost("h1", "v1.0.0", entity.HostAutoUpdatePolicy_USERS_EMPTY)
	env.addSession("s1", "h1")
	env.client.setUsers("s1", 0)
	env.client.setListedSessions(&headlessv1.Session{Id: "s1", UsersCount: 0})
	env.stopper.err = errors.New("RPC: container unreachable")

	env.notifyLatest(t, newImage("v2.0.0", "v2.0.0", false))

	assert.Equal(t, 0, env.hostRepo.restartCount("h1"),
		"restart must not fire while sessions remain (stop failed)")
	assert.True(t, env.orch.IsHostDraining("h1"))
}

func TestOrchestrator_StopFailsWhenSessionStopperNotWired(t *testing.T) {
	t.Parallel()

	hr := newOrchestratorHostRepo()
	sr := &orchestratorSessionRepo{}
	o := NewHostUpgradeOrchestrator(hr, sr, fakeAccountFetcher{}, &fakeReleaseResolver{}, &config.WorkerConfig{
		UpgradeCheckInterval: time.Hour,
	})
	// Deliberately do NOT SetSessionStopper.

	err := o.stopSession(t.Context(), "any-session")
	require.Error(t, err, "stopSession with no wired SessionStopper must surface an error")
}

// --- abort then re-enroll -----------------------------------------------

func TestOrchestrator_NewImageAfterAbortReEnrollsHost(t *testing.T) {
	t.Parallel()

	env := newOrchestratorTestEnv(t)
	env.addRunningHost("h1", "v1.0.0", entity.HostAutoUpdatePolicy_USERS_EMPTY)
	env.client.setListedSessions() // no sessions

	// Queue exactly maxRestartAttempts failures so the first cycle aborts.
	env.hostRepo.mu.Lock()

	for range 5 {
		env.hostRepo.restartErrs["h1"] = append(env.hostRepo.restartErrs["h1"], errors.New("transient daemon issue"))
	}

	env.hostRepo.mu.Unlock()

	env.notifyLatest(t, newImage("v2.0.0", "v2.0.0", false))

	for range 4 {
		env.orch.reconcileAllDraining(t.Context())
	}

	require.False(t, env.orch.IsHostDraining("h1"), "host should have been removed from drain set")

	// A subsequent new-image notification (for a different tag) must
	// re-enroll the host from scratch.
	env.hostRepo.mu.Lock()
	env.hostRepo.hosts["h1"].AppVersion = "v1.0.0" // still on the old AppVersion
	env.hostRepo.mu.Unlock()

	env.notifyLatest(t, newImage("v3.0.0", "v3.0.0", false))

	assert.Equal(t, 1, env.hostRepo.restartCount("h1"),
		"after abort, a fresh new-image notification must succeed in restarting the host")
	assert.False(t, env.orch.IsHostDraining("h1"),
		"the successful re-enroll restart should also clear drain set")
}

// --- NoopHostDrainer ----------------------------------------------------

func TestOrchestrator_NoopHostDrainer(t *testing.T) {
	t.Parallel()

	var d port.HostDrainer = port.NoopHostDrainer{}

	assert.False(t, d.IsHostDraining("anything"))
}

// --- helpers ------------------------------------------------------------
