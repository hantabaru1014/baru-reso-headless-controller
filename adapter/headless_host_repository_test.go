package adapter_test

import (
	"context"
	"testing"
	"time"

	"github.com/hantabaru1014/baru-reso-headless-controller/adapter"
	"github.com/hantabaru1014/baru-reso-headless-controller/adapter/hostconnector"
	hostconnectormock "github.com/hantabaru1014/baru-reso-headless-controller/adapter/hostconnector/mock"
	"github.com/hantabaru1014/baru-reso-headless-controller/config"
	"github.com/hantabaru1014/baru-reso-headless-controller/domain"
	"github.com/hantabaru1014/baru-reso-headless-controller/domain/entity"
	headlessv1 "github.com/hantabaru1014/baru-reso-headless-controller/pbgen/headless/v1"
	"github.com/hantabaru1014/baru-reso-headless-controller/testutil"
	"github.com/hantabaru1014/baru-reso-headless-controller/usecase/port"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// 同じホストへの Restart が並行したとき、後から来た方は待たずに ErrHostRestartInProgress で
// 失敗し、コンテナ (connector.Start) は 1 つしか作られないことを確かめる.
func TestHeadlessHostRepository_Restart_RejectsConcurrentRestart(t *testing.T) {
	queries, pool := testutil.SetupTestDB(t)
	testutil.CleanupTables(t, pool)

	ctrl := gomock.NewController(t)
	connector := hostconnectormock.NewMockHostConnector(ctrl)
	repo := adapter.NewHeadlessHostRepository(queries, connector, &config.GRPCConfig{})

	testutil.CreateTestHeadlessAccount(t, queries, "U-test", "test@example.test", "password")
	host := testutil.CreateTestHeadlessHost(t, queries, "U-test", "TestHost", entity.HeadlessHostStatus_RUNNING)

	params := port.HeadlessHostStartParams{
		ContainerImageTag: "v2.0.0",
		StartupConfig:     &headlessv1.StartupConfig{},
		AutoUpdatePolicy:  entity.HostAutoUpdatePolicy_USERS_EMPTY,
	}

	// 1 本目の Restart を旧コンテナの停止中に止めておく.
	stopEntered := make(chan struct{})
	releaseStop := make(chan struct{})

	connector.EXPECT().Stop(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(context.Context, hostconnector.HostConnectString, int) error {
			close(stopEntered)
			<-releaseStop

			return nil
		}).Times(1)
	connector.EXPECT().Remove(gomock.Any(), gomock.Any()).Return(nil).Times(1)
	connector.EXPECT().Start(gomock.Any(), gomock.Any()).Return(hostconnector.HostConnectString("new-container"), nil).Times(1)

	firstErr := make(chan error, 1)

	go func() {
		firstErr <- repo.Restart(context.WithoutCancel(t.Context()), host.ID, params, 10)
	}()

	select {
	case <-stopEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("first Restart did not reach connector.Stop")
	}

	// 2 本目は 1 本目の完了を待たずに専用エラーで失敗する.
	err := repo.Restart(t.Context(), host.ID, params, 10)
	require.ErrorIs(t, err, domain.ErrHostRestartInProgress)

	close(releaseStop)
	require.NoError(t, <-firstErr)

	got, err := queries.GetHost(t.Context(), host.ID)
	require.NoError(t, err)
	assert.Equal(t, "new-container", got.ConnectString)
	assert.Equal(t, host.InstanceCount+1, got.InstanceCount, "rejected Restart must not bump the instance count")

	// 完了後はロックが解放され、次の Restart を受け付ける.
	connector.EXPECT().Stop(gomock.Any(), hostconnector.HostConnectString("new-container"), gomock.Any()).Return(nil).Times(1)
	connector.EXPECT().Remove(gomock.Any(), gomock.Any()).Return(nil).Times(1)
	connector.EXPECT().Start(gomock.Any(), gomock.Any()).Return(hostconnector.HostConnectString("newer-container"), nil).Times(1)

	require.NoError(t, repo.Restart(t.Context(), host.ID, params, 10))
}
