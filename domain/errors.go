package domain

import "errors"

var (
	ErrNotFound         = errors.New("not found")
	ErrUnauthenticated  = errors.New("unauthenticated")
	ErrPermissionDenied = errors.New("permission denied")
	ErrAlreadyExists    = errors.New("already exists")

	// ErrHostRestartInProgress は同じホストの Restart が実行中のため、別の Restart 要求を
	// 待たせずに拒否したことを表す. 並行に Restart するとコンテナが二重に作られ、
	// 片方が追跡されないまま孤児化するので受け付けない.
	ErrHostRestartInProgress = errors.New("host restart already in progress")
)

// DetailedError は「一行のエラーメッセージとは別に、長い詳細 (ビルドログ等) を
// 併せ持つエラー」. async_job worker が errors.As で拾い、詳細を async_job_logs に
// 保存して job 履歴のエラー詳細ダイアログから参照できるようにする.
type DetailedError interface {
	error
	// ErrorDetail は詳細本文を返す. 空文字なら詳細なしとして扱われる.
	ErrorDetail() string
}

// SystemUserID は CLI / 内部 worker が「特定の利用者を持たない操作」を行うときの
// 実行主体ユーザー ID. マイグレーション 20260628120000_seed_system_user で
// users / group_members に投入されている.
const SystemUserID = "system"
