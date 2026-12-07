package script

import "github.com/sweetpotato0/go-sandbox"

// PendingCleanup 返回该执行器下待清理的工作区及最近错误。
func (e *Executor) PendingCleanup() map[string]sandbox.CleanupFailure {
	return e.manager.PendingCleanup()
}

// RetryCleanup 在存储恢复后，按 PendingCleanup 返回的 ID 再次删除工作区。
func (e *Executor) RetryCleanup(id string) error {
	return e.manager.RetryCleanup(id)
}
