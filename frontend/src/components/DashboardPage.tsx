import type { AuditEvent, DashboardSnapshot, UsageRecord } from '../api/types'
import { Icon } from './Icon'

type DashboardPageProps = {
  snapshot: DashboardSnapshot | null
  loading: boolean
  error: string | null
  onRetry: () => void
}

const numberFormatter = new Intl.NumberFormat('zh-CN')
const dateFormatter = new Intl.DateTimeFormat('zh-CN', {
  month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', hour12: false,
})

const auditActions: Record<string, string> = {
  'auth.login': '后台登录',
  'user.create': '创建用户',
  'api_token.create': '创建令牌',
  'api_token.revoke': '撤销令牌',
  'api_token.quota.update': '调整额度',
  'provider_channel.create': '创建渠道',
  'provider_channel.status.update': '切换渠道状态',
  'provider_channel.credential.rotate': '轮换渠道凭据',
  'provider_channel.routing.update': '更新路由配置',
  'model.chat_completions': 'Chat Completions 调用',
  'model.responses': 'Responses 调用',
}

const outcomeLabels: Record<AuditEvent['outcome'], string> = {
  success: '成功',
  denied: '已拒绝',
  rejected: '无效请求',
  failure: '失败',
}

function formatNumber(value: number): string {
  return numberFormatter.format(value)
}

function formatDuration(totalSeconds: number): string {
  const seconds = Math.max(0, Math.floor(totalSeconds))
  const days = Math.floor(seconds / 86_400)
  const hours = Math.floor((seconds % 86_400) / 3_600)
  const minutes = Math.floor((seconds % 3_600) / 60)
  if (days > 0) return `${days} 天 ${hours} 小时`
  if (hours > 0) return `${hours} 小时 ${minutes} 分钟`
  if (minutes > 0) return `${minutes} 分钟`
  return `${seconds} 秒`
}

function formatBytes(bytes: number): string {
  const value = Math.max(0, bytes)
  if (value < 1024) return `${formatNumber(value)} B`
  if (value < 1024 ** 2) return `${(value / 1024).toFixed(1)} KiB`
  if (value < 1024 ** 3) return `${(value / 1024 ** 2).toFixed(1)} MiB`
  return `${(value / 1024 ** 3).toFixed(1)} GiB`
}

function formatDate(value: string): string {
  const date = new Date(value)
  return Number.isNaN(date.getTime()) ? '—' : dateFormatter.format(date)
}

function activeToken(status: string, expiresAt: string | null): boolean {
  if (status !== 'active') {
    return false
  }
  return expiresAt === null || new Date(expiresAt).getTime() > Date.now()
}

function operationLabel(record: UsageRecord): string {
  return record.operation === 'chat_completions' ? 'Chat Completions' : 'Responses'
}

function LoadingDashboard() {
  return (
    <div className="dashboard-loading" role="status" aria-label="正在加载运行概览">
      <div className="skeleton skeleton--banner" />
      <div className="metric-grid">
        {[0, 1, 2, 3].map((item) => <div className="skeleton skeleton--metric" key={item} />)}
      </div>
      <div className="dashboard-grid">
        <div className="skeleton skeleton--panel" />
        <div className="skeleton skeleton--panel" />
      </div>
      <span className="sr-only">正在加载运行概览</span>
    </div>
  )
}

function EmptyState({ children }: { children: string }) {
  return (
    <div className="empty-state">
      <span className="empty-state__mark" aria-hidden="true">···</span>
      <p>{children}</p>
    </div>
  )
}

export function DashboardPage({ snapshot, loading, error, onRetry }: DashboardPageProps) {
  if (loading && !snapshot) {
    return <LoadingDashboard />
  }
  if (!snapshot) {
    return (
      <section className="load-error" role="alert">
        <span className="load-error__icon"><Icon name="pulse" size={24} /></span>
        <h2>概览暂时无法加载</h2>
        <p>{error ?? '请确认后端服务和数据库已经就绪。'}</p>
        <button className="button button--secondary" onClick={onRetry} type="button">
          <Icon name="refresh" size={16} />重新加载
        </button>
      </section>
    )
  }

  const activeUsers = snapshot.users.filter((user) => user.status === 'active').length
  const activeTokens = snapshot.apiTokens.filter((token) => activeToken(token.status, token.expires_at)).length
  const activeChannels = snapshot.channels.filter((channel) => channel.status === 'active').length
  const recentOutput = snapshot.usage.reduce((total, record) => total + record.usage.output_tokens, 0)
  const providers = ['openai', 'anthropic', 'gemini'] as const

  return (
    <div className="dashboard">
      {error && (
        <div className="inline-alert" role="alert">
          <span>保留上一次数据；本次刷新失败：{error}</span>
          <button onClick={onRetry} type="button">重试</button>
        </div>
      )}

      <section className={`system-banner${snapshot.ready ? '' : ' system-banner--warning'}`} aria-labelledby="system-status-title">
        <div className="system-banner__status">
          <span className={`status-pulse${snapshot.ready ? '' : ' status-pulse--warning'}`} aria-hidden="true" />
          <div>
            <p className="eyebrow">SYSTEM STATUS</p>
            <h2 id="system-status-title">{snapshot.ready ? '所有核心服务运行正常' : '进程在线，关键依赖尚未就绪'}</h2>
            <p>{snapshot.health.service} · {snapshot.health.version} · {snapshot.ready ? '数据库连接可用' : '请检查数据库状态'}</p>
          </div>
        </div>
        <div className="provider-summary" aria-label="渠道协议分布">
          {providers.map((provider) => {
            const count = snapshot.channels.filter((channel) => channel.provider === provider).length
            return <span key={provider}><i className={`provider-mark provider-mark--${provider}`} />{provider}<strong>{count}</strong></span>
          })}
        </div>
      </section>

      <section className="metric-grid" aria-label="核心指标">
        <article className="metric-card">
          <span className="metric-card__icon"><Icon name="users" /></span>
          <p>启用用户</p>
          <strong>{formatNumber(activeUsers)}</strong>
          <small>共 {formatNumber(snapshot.users.length)} 个后台账号</small>
        </article>
        <article className="metric-card">
          <span className="metric-card__icon"><Icon name="key" /></span>
          <p>活动 API 令牌</p>
          <strong>{formatNumber(activeTokens)}</strong>
          <small>共 {formatNumber(snapshot.apiTokens.length)} 个令牌</small>
        </article>
        <article className="metric-card">
          <span className="metric-card__icon"><Icon name="channels" /></span>
          <p>启用渠道</p>
          <strong>{formatNumber(activeChannels)}</strong>
          <small>共 {formatNumber(snapshot.channels.length)} 个渠道</small>
        </article>
        <article className="metric-card metric-card--accent">
          <span className="metric-card__icon"><Icon name="activity" /></span>
          <p>最近 20 次输出</p>
          <strong>{formatNumber(recentOutput)}</strong>
          <small>已结算输出令牌</small>
        </article>
      </section>

      <section className="panel diagnostics-panel" aria-labelledby="diagnostics-title">
        <header className="panel__header">
          <div>
            <p className="eyebrow">RUNTIME DIAGNOSTICS</p>
            <h2 id="diagnostics-title">运行诊断</h2>
          </div>
          <span className={`diagnostics-state diagnostics-state--${snapshot.diagnostics.status}`}>
            {snapshot.diagnostics.status === 'ok' ? '运行正常' : '需要关注'}
          </span>
        </header>
        <div className="diagnostics-grid">
          <div className="diagnostic-cell">
            <span>持续运行</span>
            <strong>{formatDuration(snapshot.diagnostics.service.uptime_seconds)}</strong>
            <small>启动于 {formatDate(snapshot.diagnostics.service.started_at)}</small>
          </div>
          <div className="diagnostic-cell">
            <span>HTTP 请求</span>
            <strong>{formatNumber(snapshot.diagnostics.http.requests_total)}</strong>
            <small>{formatNumber(snapshot.diagnostics.http.errors_total)} 次错误</small>
          </div>
          <div className="diagnostic-cell">
            <span>当前在途</span>
            <strong>{formatNumber(snapshot.diagnostics.http.in_flight)}</strong>
            <small>正在处理的请求</small>
          </div>
          <div className="diagnostic-cell">
            <span>数据库探测</span>
            <strong>{formatNumber(snapshot.diagnostics.database.ping_latency_ms)} ms</strong>
            <small>{snapshot.diagnostics.database.status === 'ok' ? '连接可用' : '暂不可用'}</small>
          </div>
          <div className="diagnostic-cell">
            <span>数据库连接</span>
            <strong>{formatNumber(snapshot.diagnostics.database.open_connections)}</strong>
            <small>{formatNumber(snapshot.diagnostics.database.in_use_connections)} 使用中 · {formatNumber(snapshot.diagnostics.database.idle_connections)} 空闲</small>
          </div>
          <div className="diagnostic-cell">
            <span>等待连接</span>
            <strong>{formatNumber(snapshot.diagnostics.database.wait_count)}</strong>
            <small>累计 {formatNumber(snapshot.diagnostics.database.wait_duration_ms)} ms</small>
          </div>
          <div className="diagnostic-cell">
            <span>Go 协程</span>
            <strong>{formatNumber(snapshot.diagnostics.runtime.goroutines)}</strong>
            <small>{snapshot.diagnostics.runtime.go_version}</small>
          </div>
          <div className="diagnostic-cell">
            <span>活动堆内存</span>
            <strong>{formatBytes(snapshot.diagnostics.runtime.heap_alloc_bytes)}</strong>
            <small>{formatNumber(snapshot.diagnostics.runtime.gc_cycles)} 次 GC</small>
          </div>
        </div>
      </section>

      <section className="dashboard-grid">
        <article className="panel panel--usage">
          <header className="panel__header">
            <div>
              <p className="eyebrow">RECENT USAGE</p>
              <h2>近期模型调用</h2>
            </div>
            <span className="panel__count">{snapshot.usage.length} 条</span>
          </header>
          {snapshot.usage.length === 0 ? (
            <EmptyState>尚无已结算的模型调用</EmptyState>
          ) : (
            <div className="table-scroll">
              <table>
                <thead>
                  <tr><th>时间</th><th>接口 / 模型</th><th>服务商</th><th>输入</th><th>输出</th></tr>
                </thead>
                <tbody>
                  {snapshot.usage.slice(0, 8).map((record) => (
                    <tr key={record.id}>
                      <td><time dateTime={record.settled_at}>{formatDate(record.settled_at)}</time></td>
                      <td><strong>{operationLabel(record)}</strong><span>{record.model}</span></td>
                      <td><span className={`provider-badge provider-badge--${record.provider}`}>{record.provider}</span></td>
                      <td>{formatNumber(record.usage.input_tokens)}</td>
                      <td>{formatNumber(record.usage.output_tokens)}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </article>

        <article className="panel panel--audit">
          <header className="panel__header">
            <div>
              <p className="eyebrow">SECURITY TRAIL</p>
              <h2>最近安全事件</h2>
            </div>
            <span className="panel__count">{snapshot.auditEvents.length} 条</span>
          </header>
          {snapshot.auditEvents.length === 0 ? (
            <EmptyState>尚无可显示的审计事件</EmptyState>
          ) : (
            <ol className="audit-list">
              {snapshot.auditEvents.slice(0, 8).map((event) => (
                <li key={event.id}>
                  <span className={`audit-state audit-state--${event.outcome}`} aria-hidden="true" />
                  <div>
                    <strong>{auditActions[event.action] ?? event.action}</strong>
                    <span>{event.source_ip} · HTTP {event.http_status}</span>
                  </div>
                  <div className="audit-list__meta">
                    <span className={`outcome outcome--${event.outcome}`}>{outcomeLabels[event.outcome]}</span>
                    <time dateTime={event.created_at}>{formatDate(event.created_at)}</time>
                  </div>
                </li>
              ))}
            </ol>
          )}
        </article>
      </section>
    </div>
  )
}
