import type { ReactNode } from 'react'
import type { User } from '../api/types'
import { Brand } from './Brand'
import { Icon } from './Icon'

type AdminShellProps = {
  user: User
  refreshedAt: Date | null
  refreshing: boolean
  onRefresh: () => void
  onLogout: () => void
  children: ReactNode
}

const navigation = [
  { label: '运行概览', icon: 'overview' as const, active: true },
  { label: '渠道管理', icon: 'channels' as const, active: false },
  { label: '访问控制', icon: 'users' as const, active: false },
  { label: '审计与用量', icon: 'activity' as const, active: false },
]

function initials(email: string): string {
  const first = email.trim().charAt(0)
  return first ? first.toUpperCase() : 'A'
}

function refreshTime(date: Date | null): string {
  if (!date) {
    return '等待首次同步'
  }
  return `更新于 ${new Intl.DateTimeFormat('zh-CN', {
    hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false,
  }).format(date)}`
}

export function AdminShell({
  user,
  refreshedAt,
  refreshing,
  onRefresh,
  onLogout,
  children,
}: AdminShellProps) {
  return (
    <div className="admin-layout">
      <aside className="sidebar">
        <Brand compact />
        <nav className="sidebar__nav" aria-label="管理后台导航">
          <p className="sidebar__label">CONTROL PLANE</p>
          {navigation.map((item) => (
            <button
              aria-current={item.active ? 'page' : undefined}
              aria-disabled={!item.active}
              className={`nav-item${item.active ? ' nav-item--active' : ''}`}
              disabled={!item.active}
              key={item.label}
              type="button"
            >
              <Icon name={item.icon} />
              <span>{item.label}</span>
              {!item.active && <small>即将开放</small>}
            </button>
          ))}
        </nav>
        <div className="sidebar__footer">
          <span className="status-dot status-dot--online" />
          <div>
            <strong>控制台已连接</strong>
            <span>安全会话 · v0.1</span>
          </div>
        </div>
      </aside>

      <div className="admin-main">
        <header className="topbar">
          <div>
            <p className="topbar__overline">ASTER GATEWAY / OVERVIEW</p>
            <h1>运行概览</h1>
          </div>
          <div className="topbar__actions">
            <div className="refresh-meta" role="status" aria-live="polite">
              <span>{refreshing ? '正在同步数据…' : refreshTime(refreshedAt)}</span>
              <button className="icon-button" onClick={onRefresh} disabled={refreshing} type="button" aria-label="刷新概览数据">
                <Icon name="refresh" />
              </button>
            </div>
            <div className="account">
              <span className="account__avatar" aria-hidden="true">{initials(user.email)}</span>
              <span className="account__identity">
                <strong>{user.email}</strong>
                <small>管理员</small>
              </span>
              <button className="icon-button" onClick={onLogout} type="button" aria-label="退出登录">
                <Icon name="logout" />
              </button>
            </div>
          </div>
        </header>
        <main className="workspace">{children}</main>
      </div>
    </div>
  )
}
