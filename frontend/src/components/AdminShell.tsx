import type { ReactNode } from 'react'
import type { User } from '../api/types'
import { Brand } from './Brand'
import { Icon } from './Icon'

type AdminShellProps = {
  user: User
  activeView: AdminView
  title: string
  overline: string
  description: string
  refreshedAt: Date | null
  refreshing: boolean
  refreshLabel: string
  onRefresh: () => void
  onNavigate: (view: AdminView) => void
  onLogout: () => void
  children: ReactNode
}

export type AdminView = 'overview' | 'channels' | 'access' | 'activity'

const navigation = [
  { label: '运行概览', icon: 'overview' as const, view: 'overview' as const },
  { label: '渠道管理', icon: 'channels' as const, view: 'channels' as const },
  { label: '访问控制', icon: 'users' as const, view: 'access' as const },
  { label: '审计与用量', icon: 'activity' as const, view: 'activity' as const },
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
  activeView,
  title,
  overline,
  description,
  refreshedAt,
  refreshing,
  refreshLabel,
  onRefresh,
  onNavigate,
  onLogout,
  children,
}: AdminShellProps) {
  return (
    <div className="admin-layout">
      <aside className="sidebar">
        <Brand compact />
        <nav className="sidebar__nav" aria-label="管理后台导航">
          <p className="sidebar__label">CONTROL PLANE</p>
          {navigation.map((item) => {
            const active = item.view === activeView
            const available = item.view !== null
            return (
              <button
                aria-current={active ? 'page' : undefined}
                aria-disabled={!available}
                className={`nav-item${active ? ' nav-item--active' : ''}`}
                disabled={!available}
                key={item.label}
                onClick={() => item.view && onNavigate(item.view)}
                type="button"
              >
                <Icon name={item.icon} />
                <span>{item.label}</span>
                {!available && <small>即将开放</small>}
              </button>
            )
          })}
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
          <div className="topbar__title">
            <p className="topbar__overline">{overline}</p>
            <h1>{title}</h1>
            <p className="topbar__description">{description}</p>
          </div>
          <div className="topbar__actions">
            <div className="refresh-meta" role="status" aria-live="polite">
              <span>{refreshing ? '正在同步数据…' : refreshTime(refreshedAt)}</span>
              <button className="icon-button" onClick={onRefresh} disabled={refreshing} type="button" aria-label={refreshLabel}>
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
