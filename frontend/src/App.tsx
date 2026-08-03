import { useState } from 'react'
import { useAuth } from './auth/useAuth'
import { useAccessControl } from './access/useAccessControl'
import { useActivityLogs } from './activity/useActivityLogs'
import { AdminShell, type AdminView } from './components/AdminShell'
import { AccessControlPage } from './components/AccessControlPage'
import { ActivityLogsPage } from './components/ActivityLogsPage'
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

function AccessConsole({ token, user, onLogout, onNavigate }: ConsoleViewProps) {
  const accessControl = useAccessControl(token, onLogout)
  return (
    <AdminShell
      activeView="access"
      description="统一管理后台身份、下游 API 令牌和输出 Token 额度。"
      onNavigate={onNavigate}
      user={user}
      title="访问控制"
      overline="ASTER GATEWAY / ACCESS"
      refreshedAt={accessControl.fetchedAt}
      refreshing={accessControl.refreshing}
      refreshLabel="刷新访问控制数据"
      onRefresh={accessControl.refresh}
      onLogout={onLogout}
    >
      <AccessControlPage controller={accessControl} currentUserID={user.id} />
    </AdminShell>
  )
}

function ActivityConsole({ token, user, onLogout, onNavigate }: ConsoleViewProps) {
  const activityLogs = useActivityLogs(token, onLogout)
  return (
    <AdminShell
      activeView="activity"
      description="追踪模型调用用量、管理动作结果和安全审计上下文。"
      onNavigate={onNavigate}
      user={user}
      title="审计与用量"
      overline="ASTER GATEWAY / ACTIVITY"
      refreshedAt={activityLogs.fetchedAt}
      refreshing={activityLogs.refreshing}
      refreshLabel="刷新审计与用量数据"
      onRefresh={activityLogs.refresh}
      onLogout={onLogout}
    >
      <ActivityLogsPage controller={activityLogs} />
    </AdminShell>
  )
}

function AuthenticatedConsole(props: AuthenticatedConsoleProps) {
  const [view, setView] = useState<AdminView>('overview')
  if (view === 'channels') {
    return <ChannelsConsole {...props} onNavigate={setView} />
  }
  if (view === 'access') {
    return <AccessConsole {...props} onNavigate={setView} />
  }
  if (view === 'activity') {
    return <ActivityConsole {...props} onNavigate={setView} />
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
