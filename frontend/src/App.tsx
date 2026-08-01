import { useAuth } from './auth/useAuth'
import { AdminShell } from './components/AdminShell'
import { Brand } from './components/Brand'
import { DashboardPage } from './components/DashboardPage'
import { LoginPage } from './components/LoginPage'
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

type AuthenticatedConsoleProps = {
  token: string
  user: Extract<ReturnType<typeof useAuth>['state'], { phase: 'authenticated' }>['user']
  onLogout: () => void
}

function AuthenticatedConsole({ token, user, onLogout }: AuthenticatedConsoleProps) {
  const dashboard = useDashboard(token, onLogout)
  return (
    <AdminShell
      user={user}
      refreshedAt={dashboard.snapshot?.fetchedAt ?? null}
      refreshing={dashboard.refreshing}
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

export function App() {
  const auth = useAuth()
  if (auth.state.phase === 'checking') {
    return <SessionCheck />
  }
  if (auth.state.phase === 'anonymous') {
    return <LoginPage onLogin={auth.login} />
  }
  return <AuthenticatedConsole token={auth.state.token} user={auth.state.user} onLogout={auth.logout} />
}
