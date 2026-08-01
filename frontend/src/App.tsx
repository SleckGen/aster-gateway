import { useState } from 'react'
import { useAuth } from './auth/useAuth'
import { AdminShell, type AdminView } from './components/AdminShell'
import { Brand } from './components/Brand'
import { ChannelsPage } from './components/ChannelsPage'
import { DashboardPage } from './components/DashboardPage'
import { LoginPage } from './components/LoginPage'
import { useChannels } from './channels/useChannels'
import { useDashboard } from './dashboard/useDashboard'

function SessionCheck() {
  return (
    <main className="session-check" role="status">
      <Brand />
      <span className="session-check__loader" aria-hidden="true" />
      <p>正在验证安全会话…</p>
    </main>
  )
}

function SessionUnavailable({ message, onLogout, onRetry }: {
  message: string
  onLogout: () => void
  onRetry: () => void
}) {
  return (
    <main className="session-check session-check--unavailable">
      <Brand />
      <section className="session-check__notice" role="alert">
        <span className="eyebrow">会话验证暂不可用</span>
        <h1>你的登录状态没有被清除</h1>
        <p>{message}</p>
        <div className="session-check__actions">
          <button className="button button--primary" onClick={onRetry} type="button">重新验证</button>
          <button className="button button--secondary" onClick={onLogout} type="button">退出并返回登录</button>
        </div>
      </section>
    </main>
  )
}

type AuthenticatedConsoleProps = {
  token: string
  user: Extract<ReturnType<typeof useAuth>['state'], { phase: 'authenticated' }>['user']
  onLogout: () => void
}

type ConsoleViewProps = AuthenticatedConsoleProps & {
  onNavigate: (view: AdminView) => void
}

function OverviewConsole({ token, user, onLogout, onNavigate }: ConsoleViewProps) {
  const dashboard = useDashboard(token, onLogout)
  return (
    <AdminShell
      activeView="overview"
      description="统一查看服务状态、核心资源和最近安全事件。"
      onNavigate={onNavigate}
      user={user}
      title="运行概览"
      overline="ASTER GATEWAY / OVERVIEW"
      refreshedAt={dashboard.snapshot?.fetchedAt ?? null}
      refreshing={dashboard.refreshing}
      refreshLabel="刷新概览数据"
      onRefresh={dashboard.refresh}
      onLogout={onLogout}
    >
      <DashboardPage
        snapshot={dashboard.snapshot}
        loading={dashboard.loading}
        error={dashboard.error}
        onRetry={dashboard.refresh}
      />
    </AdminShell>
  )
}

function ChannelsConsole({ token, user, onLogout, onNavigate }: ConsoleViewProps) {
  const channels = useChannels(token, onLogout)
  return (
    <AdminShell
      activeView="channels"
      description="统一维护上游连接、路由策略和加密凭据。"
      onNavigate={onNavigate}
      user={user}
      title="渠道管理"
      overline="ASTER GATEWAY / PROVIDERS"
      refreshedAt={channels.fetchedAt}
      refreshing={channels.refreshing}
      refreshLabel="刷新渠道列表"
      onRefresh={channels.refresh}
      onLogout={onLogout}
    >
      <ChannelsPage controller={channels} />
    </AdminShell>
  )
}

function AuthenticatedConsole(props: AuthenticatedConsoleProps) {
  const [view, setView] = useState<AdminView>('overview')
  if (view === 'channels') {
    return <ChannelsConsole {...props} onNavigate={setView} />
  }
  return <OverviewConsole {...props} onNavigate={setView} />
}

export function App() {
  const auth = useAuth()
  if (auth.state.phase === 'checking') {
    return <SessionCheck />
  }
  if (auth.state.phase === 'anonymous') {
    return <LoginPage onLogin={auth.login} />
  }
  if (auth.state.phase === 'unavailable') {
    return <SessionUnavailable message={auth.state.message} onLogout={auth.logout} onRetry={auth.retry} />
  }
  return <AuthenticatedConsole token={auth.state.token} user={auth.state.user} onLogout={auth.logout} />
}
