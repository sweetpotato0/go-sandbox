package sandbox

import "time"

// CleanupFailure 描述一个已结束且工作区尚待删除的会话。
type CleanupFailure struct {
	Attempts int   // 已失败的删除次数，包含手动重试。
	Err      error // 最近一次文件系统错误。
}

const maxCleanupAttempts = 4

// recordCleanupFailure 在单次删除操作结束时更新状态，复用会话已有的 TTL 定时器。
func (s *Session) recordCleanupFailure(err error) error {
	m := s.manager
	m.mu.Lock()
	defer m.mu.Unlock()
	s.cleanup.Attempts++
	s.cleanup.Err = err
	if !m.closed && s.cleanup.Attempts < maxCleanupAttempts {
		// 分别在 1、2、4 秒后重试。
		delay := time.Second << (s.cleanup.Attempts - 1)
		s.timer.Reset(delay)
	}
	return err
}

// PendingCleanup 返回待清理会话的副本，以会话 ID 为键。成功删除后记录随会话释放。
func (m *Manager) PendingCleanup() map[string]CleanupFailure {
	m.mu.Lock()
	defer m.mu.Unlock()
	pending := make(map[string]CleanupFailure)
	for id, s := range m.sessions {
		if s.cleanup.Err != nil {
			pending[id] = s.cleanup
		}
	}
	return pending
}

// RetryCleanup 再次尝试删除指定工作区。只接受已发生清理错误的会话 ID。
func (m *Manager) RetryCleanup(id string) error {
	m.mu.Lock()
	s := m.sessions[id]
	eligible := s != nil && s.cleanup.Err != nil
	m.mu.Unlock()
	if !eligible {
		return ErrNotFound
	}
	return s.Close()
}
