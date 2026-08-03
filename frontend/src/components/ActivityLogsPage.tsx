import { useMemo, useState } from 'react'
import type { ApiToken, AuditEvent, AuditOutcome, UsageRecord, User } from '../api/types'
import type {
  ActivityLogsController,
  AuditFilters,
  UsageFilters,
} from '../activity/useActivityLogs'
import { Icon } from './Icon'

type ActivityLogsPageProps = {
  controller: ActivityLogsController
}

type ActivityTab = 'usage' | 'audit'

const auditActions = [
  'auth.login',
  'user.create',
  'user.status.update',
  'api_token.create',
  'api_token.revoke',
  'api_token.quota.update',
  'provider_channel.create',
  'provider_channel.status.update',
  'provider_channel.credential.rotate',
  'provider_channel.routing.update',
  'model.chat_completions',
  'model.responses',
] as const

const auditActionLabels: Record<string, string> = {
  'auth.login': '后台登录',
  'user.create': '创建用户',
  'user.status.update': '更新用户状态',
  'api_token.create': '创建 API 令牌',
  'api_token.revoke': '撤销 API 令牌',
  'api_token.quota.update': '更新令牌额度',
  'provider_channel.create': '创建渠道',
  'provider_channel.status.update': '更新渠道状态',
  'provider_channel.credential.rotate': '轮换渠道凭据',
  'provider_channel.routing.update': '更新路由策略',
  'model.chat_completions': 'Chat Completions 调用',
  'model.responses': 'Responses 调用',
}

const outcomeLabels: Record<AuditOutcome, string> = {
  success: '成功',
  denied: '拒绝',
  rejected: '驳回',
  failure: '失败',
}

function formatDate(value: string): string {
  return new Intl.DateTimeFormat('zh-CN', {
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
    hour12: false,
  }).format(new Date(value))
}

function formatNumber(value: number): string {
  return new Intl.NumberFormat('zh-CN').format(value)
}

function ownerLabel(userID: string | undefined, usersByID: Map<string, User>): string {
  if (!userID) return '系统 / 未识别'
  return usersByID.get(userID)?.email ?? userID
}

function tokenLabel(apiTokenID: string | undefined, tokensByID: Map<string, ApiToken>): string {
  if (!apiTokenID) return '后台会话'
  const apiToken = tokensByID.get(apiTokenID)
  return apiToken ? `${apiToken.name} · ${apiToken.prefix}` : apiTokenID
}

function operationLabel(operation: UsageRecord['operation']): string {
  return operation === 'chat_completions' ? 'Chat Completions' : 'Responses'
}

function updateUsageFilters(
  controller: ActivityLogsController,
  changes: Partial<UsageFilters>,
): void {
  const next = { ...controller.usageFilters, ...changes }
  if (changes.userID !== undefined && changes.userID !== controller.usageFilters.userID) {
    next.apiTokenID = ''
  }
  controller.setUsageFilters(next)
}

function updateAuditFilters(
  controller: ActivityLogsController,
  changes: Partial<AuditFilters>,
): void {
  const next = { ...controller.auditFilters, ...changes }
  if (changes.actorUserID !== undefined && changes.actorUserID !== controller.auditFilters.actorUserID) {
    next.apiTokenID = ''
  }
  controller.setAuditFilters(next)
}

function UsageFiltersBar({ controller }: ActivityLogsPageProps) {
  const tokens = controller.usageFilters.userID
    ? controller.apiTokens.filter((apiToken) => apiToken.user_id === controller.usageFilters.userID)
    : controller.apiTokens

  return (
    <div className="channel-filters activity-filters" aria-label="用量筛选条件">
      <label className="compact-select">
        <span>用户</span>
        <select
          aria-label="按用户筛选用量"
          onChange={(event) => updateUsageFilters(controller, { userID: event.target.value })}
          value={controller.usageFilters.userID}
        >
          <option value="">全部用户</option>
          {controller.users.map((user) => <option key={user.id} value={user.id}>{user.email}</option>)}
        </select>
      </label>
      <label className="compact-select compact-select--wide">
        <span>令牌</span>
        <select
          aria-label="按 API 令牌筛选用量"
          onChange={(event) => updateUsageFilters(controller, { apiTokenID: event.target.value })}
          value={controller.usageFilters.apiTokenID}
        >
          <option value="">全部令牌</option>
          {tokens.map((apiToken) => (
            <option key={apiToken.id} value={apiToken.id}>{apiToken.name} · {apiToken.prefix}</option>
          ))}
        </select>
      </label>
      <label className="compact-select">
        <span>条数</span>
        <select
          aria-label="用量记录条数"
          onChange={(event) => updateUsageFilters(controller, { limit: Number(event.target.value) })}
          value={controller.usageFilters.limit}
        >
          {[20, 50, 100, 200, 500].map((limit) => <option key={limit} value={limit}>最近 {limit} 条</option>)}
        </select>
      </label>
      <span className="filter-result">当前返回 {controller.usage.length} 条</span>
    </div>
  )
}

function AuditFiltersBar({ controller }: ActivityLogsPageProps) {
  const tokens = controller.auditFilters.actorUserID
    ? controller.apiTokens.filter((apiToken) => apiToken.user_id === controller.auditFilters.actorUserID)
    : controller.apiTokens

  return (
    <div className="channel-filters activity-filters" aria-label="审计筛选条件">
      <label className="compact-select compact-select--wide">
        <span>动作</span>
        <select
          aria-label="按动作筛选审计事件"
          onChange={(event) => updateAuditFilters(controller, { action: event.target.value })}
          value={controller.auditFilters.action}
        >
          <option value="">全部动作</option>
          {auditActions.map((action) => <option key={action} value={action}>{auditActionLabels[action]}</option>)}
        </select>
      </label>
      <label className="compact-select">
        <span>结果</span>
        <select
          aria-label="按结果筛选审计事件"
          onChange={(event) => updateAuditFilters(controller, { outcome: event.target.value })}
          value={controller.auditFilters.outcome}
        >
          <option value="">全部结果</option>
          {(Object.entries(outcomeLabels) as [AuditOutcome, string][]).map(([outcome, label]) => (
            <option key={outcome} value={outcome}>{label}</option>
          ))}
        </select>
      </label>
      <label className="compact-select compact-select--wide">
        <span>操作者</span>
        <select
          aria-label="按操作者筛选审计事件"
          onChange={(event) => updateAuditFilters(controller, { actorUserID: event.target.value })}
          value={controller.auditFilters.actorUserID}
        >
          <option value="">全部用户</option>
          {controller.users.map((user) => <option key={user.id} value={user.id}>{user.email}</option>)}
        </select>
      </label>
      <label className="compact-select compact-select--wide">
        <span>令牌</span>
        <select
          aria-label="按 API 令牌筛选审计事件"
          onChange={(event) => updateAuditFilters(controller, { apiTokenID: event.target.value })}
          value={controller.auditFilters.apiTokenID}
        >
          <option value="">全部令牌</option>
          {tokens.map((apiToken) => (
            <option key={apiToken.id} value={apiToken.id}>{apiToken.name} · {apiToken.prefix}</option>
          ))}
        </select>
      </label>
      <label className="compact-select">
        <span>条数</span>
        <select
          aria-label="审计事件条数"
          onChange={(event) => updateAuditFilters(controller, { limit: Number(event.target.value) })}
          value={controller.auditFilters.limit}
        >
          {[20, 50, 100, 200].map((limit) => <option key={limit} value={limit}>最近 {limit} 条</option>)}
        </select>
      </label>
      <span className="filter-result">当前返回 {controller.auditEvents.length} 条</span>
    </div>
  )
}

function UsageTable({ controller, usersByID, tokensByID }: ActivityLogsPageProps & {
  usersByID: Map<string, User>
  tokensByID: Map<string, ApiToken>
}) {
  if (controller.usage.length === 0) {
    return <div className="directory-empty"><h3>没有符合条件的用量记录</h3><p>调整筛选条件，或在下游应用完成模型调用后再次刷新。</p></div>
  }
  return (
    <div className="channel-table-scroll">
      <table className="channel-table resource-table activity-table activity-table--usage">
        <thead><tr><th>结算时间</th><th>调用身份</th><th>请求</th><th>渠道</th><th>Token 用量</th></tr></thead>
        <tbody>
          {controller.usage.map((record) => (
            <tr key={record.id}>
              <td data-label="结算时间"><time dateTime={record.settled_at}>{formatDate(record.settled_at)}</time></td>
              <td data-label="调用身份"><div className="activity-identity"><strong>{ownerLabel(record.user_id, usersByID)}</strong><code>{tokenLabel(record.api_token_id, tokensByID)}</code></div></td>
              <td data-label="请求"><div className="activity-request"><strong>{operationLabel(record.operation)}</strong><span>{record.model}</span></div></td>
              <td data-label="渠道"><div className="activity-channel"><strong>{record.provider}</strong><code>{record.channel_id}</code></div></td>
              <td data-label="Token 用量"><dl className="usage-metrics"><div><dt>输入</dt><dd>{formatNumber(record.usage.input_tokens)}</dd></div><div><dt>输出</dt><dd>{formatNumber(record.usage.output_tokens)}</dd></div><div><dt>合计</dt><dd>{formatNumber(record.usage.total_tokens)}</dd></div></dl></td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  )
}

function AuditTable({ controller, usersByID, tokensByID }: ActivityLogsPageProps & {
  usersByID: Map<string, User>
  tokensByID: Map<string, ApiToken>
}) {
  if (controller.auditEvents.length === 0) {
    return <div className="directory-empty"><h3>没有符合条件的审计事件</h3><p>调整动作、结果或身份筛选条件后重试。</p></div>
  }
  return (
    <div className="channel-table-scroll">
      <table className="channel-table resource-table activity-table activity-table--audit">
        <thead><tr><th>发生时间</th><th>动作</th><th>操作者</th><th>结果</th><th>对象与请求</th></tr></thead>
        <tbody>
          {controller.auditEvents.map((event: AuditEvent) => (
            <tr key={event.id}>
              <td data-label="发生时间"><time dateTime={event.created_at}>{formatDate(event.created_at)}</time></td>
              <td data-label="动作"><div className="audit-action"><strong>{auditActionLabels[event.action] ?? event.action}</strong><code>{event.action}</code></div></td>
              <td data-label="操作者"><div className="activity-identity"><strong>{ownerLabel(event.actor_user_id, usersByID)}</strong><code>{tokenLabel(event.api_token_id, tokensByID)}</code></div></td>
              <td data-label="结果"><span className={`outcome-badge outcome-badge--${event.outcome}`}>{outcomeLabels[event.outcome]}</span><small className="cell-note">HTTP {event.http_status}</small></td>
              <td data-label="对象与请求"><div className="audit-context"><span>{event.subject_type && event.subject_id ? `${event.subject_type} · ${event.subject_id}` : '无资源对象'}</span><code>{event.request_id}</code><small>{event.source_ip}</small></div></td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  )
}

export function ActivityLogsPage({ controller }: ActivityLogsPageProps) {
  const [tab, setTab] = useState<ActivityTab>('usage')
  const usersByID = useMemo(() => new Map(controller.users.map((user) => [user.id, user])), [controller.users])
  const tokensByID = useMemo(() => new Map(controller.apiTokens.map((apiToken) => [apiToken.id, apiToken])), [controller.apiTokens])
  const usageTotals = useMemo(() => controller.usage.reduce((totals, record) => ({
    input: totals.input + record.usage.input_tokens,
    output: totals.output + record.usage.output_tokens,
    total: totals.total + record.usage.total_tokens,
  }), { input: 0, output: 0, total: 0 }), [controller.usage])
  const auditTotals = useMemo(() => controller.auditEvents.reduce((totals, event) => ({
    ...totals,
    [event.outcome]: totals[event.outcome] + 1,
  }), { success: 0, denied: 0, rejected: 0, failure: 0 } as Record<AuditOutcome, number>), [controller.auditEvents])

  if (controller.loading && controller.fetchedAt === null) {
    return <div className="channel-loading" aria-label="正在加载审计与用量数据"><span className="skeleton skeleton--summary" /><span className="skeleton skeleton--channel-table" /></div>
  }
  if (controller.error && controller.fetchedAt === null) {
    return (
      <section className="empty-state empty-state--error" role="alert">
        <Icon name="activity" size={24} /><h2>审计与用量数据加载失败</h2><p>{controller.error}</p>
        <button className="button button--primary" onClick={controller.refresh} type="button">重新加载</button>
      </section>
    )
  }

  return (
    <>
      {controller.error && <div className="page-alert" role="alert">{controller.error}</div>}
      {tab === 'usage' ? (
        <section className="channel-summary-grid" aria-label="当前用量汇总">
          <article className="channel-summary-card"><span>记录数</span><strong>{formatNumber(controller.usage.length)}</strong><small>当前筛选结果</small></article>
          <article className="channel-summary-card"><span>输入 Token</span><strong>{formatNumber(usageTotals.input)}</strong><small>已结算输入用量</small></article>
          <article className="channel-summary-card channel-summary-card--active"><span>输出 Token</span><strong>{formatNumber(usageTotals.output)}</strong><small>计入令牌额度</small></article>
          <article className="channel-summary-card"><span>总 Token</span><strong>{formatNumber(usageTotals.total)}</strong><small>输入与输出合计</small></article>
        </section>
      ) : (
        <section className="channel-summary-grid" aria-label="当前审计汇总">
          <article className="channel-summary-card"><span>事件数</span><strong>{formatNumber(controller.auditEvents.length)}</strong><small>当前筛选结果</small></article>
          <article className="channel-summary-card channel-summary-card--active"><span>成功</span><strong>{formatNumber(auditTotals.success)}</strong><small>动作已完成</small></article>
          <article className="channel-summary-card"><span>拒绝 / 驳回</span><strong>{formatNumber(auditTotals.denied + auditTotals.rejected)}</strong><small>权限或请求约束</small></article>
          <article className="channel-summary-card"><span>失败</span><strong>{formatNumber(auditTotals.failure)}</strong><small>服务处理失败</small></article>
        </section>
      )}

      <section className="resource-directory activity-directory">
        <header className="resource-directory__header">
          <div><p className="eyebrow">TRACE & ACCOUNTING</p><h2>审计与用量</h2><p>核对模型调用消耗、管理动作结果和请求追踪标识。</p></div>
          <span className="activity-directory__hint"><Icon name="shield" size={15} />只读记录</span>
        </header>
        <div className="resource-tabs" role="tablist" aria-label="审计与用量记录">
          <button aria-selected={tab === 'usage'} className={tab === 'usage' ? 'is-active' : ''} onClick={() => setTab('usage')} role="tab" type="button">用量记录 <span>{controller.usage.length}</span></button>
          <button aria-selected={tab === 'audit'} className={tab === 'audit' ? 'is-active' : ''} onClick={() => setTab('audit')} role="tab" type="button">审计事件 <span>{controller.auditEvents.length}</span></button>
        </div>
        {tab === 'usage' ? (
          <><UsageFiltersBar controller={controller} /><UsageTable controller={controller} usersByID={usersByID} tokensByID={tokensByID} /></>
        ) : (
          <><AuditFiltersBar controller={controller} /><AuditTable controller={controller} usersByID={usersByID} tokensByID={tokensByID} /></>
        )}
      </section>
    </>
  )
}
