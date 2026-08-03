import { useEffect, useMemo, useState, type FormEvent } from 'react'
import type {
  ApiToken,
  CreateApiTokenInput,
  CreatedApiToken,
  CreateUserInput,
  User,
  UserRole,
} from '../api/types'
import { accessErrorMessage, type AccessControlController } from '../access/useAccessControl'
import { Icon } from './Icon'
import { Modal } from './Modal'

type AccessControlPageProps = {
  controller: AccessControlController
  currentUserID: string
}

type AccessTab = 'users' | 'tokens'

function formatDate(value: string | null | undefined): string {
  if (!value) return '—'
  return new Intl.DateTimeFormat('zh-CN', {
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    hour12: false,
  }).format(new Date(value))
}

function formatNumber(value: number): string {
  return new Intl.NumberFormat('zh-CN').format(value)
}

function activeApiToken(apiToken: ApiToken): boolean {
  return apiToken.status === 'active' &&
    (apiToken.expires_at === null || new Date(apiToken.expires_at).getTime() > Date.now())
}

function CreateUserDialog({ controller, onClose, onCreated }: {
  controller: AccessControlController
  onClose: () => void
  onCreated: (user: User) => void
}) {
  const [error, setError] = useState<string | null>(null)
  const busy = controller.pending['user:create'] === 'create-user'

  const submit = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    const form = event.currentTarget
    const data = new FormData(form)
    const passwordInput = form.elements.namedItem('password') as HTMLInputElement
    const input: CreateUserInput = {
      email: String(data.get('email') ?? ''),
      password: passwordInput.value,
      role: String(data.get('role') ?? 'operator') as UserRole,
    }
    setError(null)
    try {
      const user = await controller.createUser(input)
      passwordInput.value = ''
      onCreated(user)
    } catch (requestError) {
      passwordInput.value = ''
      passwordInput.focus()
      setError(accessErrorMessage(requestError))
    }
  }

  return (
    <Modal
      busy={busy}
      description="创建后账号立即启用。管理员拥有全部控制台管理权限。"
      onClose={onClose}
      title="创建后台用户"
    >
      <form className="channel-form" onSubmit={submit}>
        {error && <div className="inline-alert inline-alert--danger" role="alert">{error}</div>}
        <label className="field">
          <span>登录邮箱</span>
          <input
            autoComplete="off"
            data-modal-autofocus=""
            maxLength={254}
            name="email"
            placeholder="operator@example.com"
            required
            type="email"
          />
          <small>邮箱会转换为小写并作为唯一登录标识。</small>
        </label>
        <label className="field">
          <span>初始密码</span>
          <input
            autoComplete="new-password"
            maxLength={72}
            minLength={12}
            name="password"
            placeholder="至少 12 个字符"
            required
            type="password"
          />
          <small>密码只用于本次提交，不会进入页面状态或日志。</small>
        </label>
        <label className="field">
          <span>角色</span>
          <select defaultValue="operator" name="role">
            <option value="operator">操作员</option>
            <option value="admin">管理员</option>
          </select>
          <small>管理员可以创建用户、令牌和渠道；操作员当前不能进入管理控制台。</small>
        </label>
        <footer className="modal__actions">
          <button className="button button--secondary" disabled={busy} onClick={onClose} type="button">取消</button>
          <button className="button button--primary" disabled={busy} type="submit">
            <Icon name="plus" size={16} />
            {busy ? '正在创建…' : '创建用户'}
          </button>
        </footer>
      </form>
    </Modal>
  )
}

function CreateTokenDialog({ controller, onClose, onCreated }: {
  controller: AccessControlController
  onClose: () => void
  onCreated: (created: CreatedApiToken) => void
}) {
  const [quotaMode, setQuotaMode] = useState<'unlimited' | 'limited'>('unlimited')
  const [error, setError] = useState<string | null>(null)
  const activeUsers = controller.users.filter((user) => user.status === 'active')
  const busy = controller.pending['token:create'] === 'create-token'

  const submit = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    const form = event.currentTarget
    const data = new FormData(form)
    const expiresAt = String(data.get('expires_at') ?? '')
    const quotaValue = String(data.get('output_token_limit') ?? '')
    const parsedQuota = quotaMode === 'limited' ? Number(quotaValue) : null
    if (parsedQuota !== null && (!Number.isSafeInteger(parsedQuota) || parsedQuota < 1)) {
      setError('有限额度必须是大于 0 的安全整数')
      return
    }
    const parsedExpiresAt = expiresAt ? new Date(expiresAt) : null
    if (parsedExpiresAt && Number.isNaN(parsedExpiresAt.getTime())) {
      setError('失效时间格式无效，请重新选择')
      return
    }
    const input: CreateApiTokenInput = {
      user_id: String(data.get('user_id') ?? ''),
      name: String(data.get('name') ?? ''),
      expires_at: parsedExpiresAt?.toISOString() ?? null,
      output_token_limit: parsedQuota,
    }
    setError(null)
    try {
      onCreated(await controller.createApiToken(input))
    } catch (requestError) {
      setError(accessErrorMessage(requestError))
    }
  }

  return (
    <Modal
      busy={busy}
      description="完整令牌只会在创建成功后显示一次，请立即保存到安全位置。"
      onClose={onClose}
      title="创建 API 令牌"
      wide
    >
      <form className="channel-form" onSubmit={submit}>
        {error && <div className="inline-alert inline-alert--danger" role="alert">{error}</div>}
        {activeUsers.length === 0 && (
          <div className="inline-alert inline-alert--danger" role="alert">没有可用的启用用户，请先创建或启用用户。</div>
        )}
        <div className="form-grid form-grid--two">
          <label className="field">
            <span>所属用户</span>
            <select data-modal-autofocus="" name="user_id" required>
              {activeUsers.map((user) => <option key={user.id} value={user.id}>{user.email}</option>)}
            </select>
            <small>用户停用后，此令牌也会立即失效。</small>
          </label>
          <label className="field">
            <span>用途名称</span>
            <input maxLength={80} name="name" placeholder="例如：本地开发" required />
            <small>用于管理识别，不会成为令牌的一部分。</small>
          </label>
        </div>
        <label className="field">
          <span>失效时间（可选）</span>
          <input name="expires_at" type="datetime-local" />
          <small>留空表示不设置固定失效时间，仍可随时撤销。</small>
        </label>
        <div className="field">
          <span>全生命周期输出额度</span>
          <div className="segmented-control" role="group" aria-label="输出额度模式">
            <button
              aria-pressed={quotaMode === 'unlimited'}
              className={quotaMode === 'unlimited' ? 'is-active' : ''}
              onClick={() => setQuotaMode('unlimited')}
              type="button"
            >无限额度</button>
            <button
              aria-pressed={quotaMode === 'limited'}
              className={quotaMode === 'limited' ? 'is-active' : ''}
              onClick={() => setQuotaMode('limited')}
              type="button"
            >有限额度</button>
          </div>
          {quotaMode === 'limited' && (
            <input
              aria-label="输出 Token 额度上限"
              max="9000000000000000"
              min="1"
              name="output_token_limit"
              placeholder="例如：1000000"
              required
              type="number"
            />
          )}
          <small>有限额度不足时，模型请求会在调用上游前被拒绝。</small>
        </div>
        <footer className="modal__actions">
          <button className="button button--secondary" disabled={busy} onClick={onClose} type="button">取消</button>
          <button className="button button--primary" disabled={busy || activeUsers.length === 0} type="submit">
            <Icon name="key" size={16} />
            {busy ? '正在创建…' : '创建令牌'}
          </button>
        </footer>
      </form>
    </Modal>
  )
}

function TokenSecretDialog({ created, onClose }: { created: CreatedApiToken; onClose: () => void }) {
  const [copyState, setCopyState] = useState<'idle' | 'copied' | 'failed'>('idle')

  const copy = async () => {
    try {
      await navigator.clipboard.writeText(created.token)
      setCopyState('copied')
    } catch {
      setCopyState('failed')
    }
  }

  return (
    <Modal
      description="这是唯一一次显示完整令牌。关闭后，网关无法再次读取它。"
      onClose={onClose}
      title="立即保存 API 令牌"
      wide
    >
      <div className="token-secret">
        <div className="inline-alert inline-alert--warning" role="alert">
          请把令牌保存到密码管理器或部署平台的密钥存储中，不要提交到代码仓库。
        </div>
        <div className="token-secret__value">
          <code>{created.token}</code>
          <button className="button button--secondary" onClick={copy} type="button">
            {copyState === 'copied' ? '已复制' : '复制令牌'}
          </button>
        </div>
        {copyState === 'failed' && <p className="form-error" role="alert">浏览器未允许复制，请手工选择并复制。</p>}
        {copyState === 'copied' && <p className="copy-status" role="status">完整令牌已复制到剪贴板。</p>}
        <dl className="token-secret__meta">
          <div><dt>名称</dt><dd>{created.api_token.name}</dd></div>
          <div><dt>安全前缀</dt><dd><code>{created.api_token.prefix}</code></dd></div>
        </dl>
        <footer className="modal__actions">
          <button className="button button--primary" data-modal-autofocus="" onClick={onClose} type="button">我已安全保存</button>
        </footer>
      </div>
    </Modal>
  )
}

function ManageTokenDialog({ apiToken, controller, owner, onClose, onSuccess }: {
  apiToken: ApiToken
  controller: AccessControlController
  owner: User | undefined
  onClose: () => void
  onSuccess: (message: string) => void
}) {
  const [quotaMode, setQuotaMode] = useState<'unlimited' | 'limited'>(
    apiToken.output_token_limit === null ? 'unlimited' : 'limited',
  )
  const [error, setError] = useState<string | null>(null)
  const operation = controller.pending[`token:${apiToken.id}`]
  const busy = operation !== undefined

  const submitQuota = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    const data = new FormData(event.currentTarget)
    const rawValue = String(data.get('output_token_limit') ?? '')
    const outputTokenLimit = quotaMode === 'limited' ? Number(rawValue) : null
    if (outputTokenLimit !== null && (!Number.isSafeInteger(outputTokenLimit) || outputTokenLimit < 1)) {
      setError('有限额度必须是大于 0 的安全整数')
      return
    }
    setError(null)
    try {
      await controller.updateApiTokenQuota(apiToken, outputTokenLimit)
      onSuccess('API 令牌额度已更新')
    } catch (requestError) {
      setError(accessErrorMessage(requestError))
    }
  }

  const revoke = async () => {
    setError(null)
    try {
      await controller.revokeApiToken(apiToken)
      onSuccess('API 令牌已永久撤销')
      onClose()
    } catch (requestError) {
      setError(accessErrorMessage(requestError))
    }
  }

  return (
    <Modal
      busy={busy}
      description={`${owner?.email ?? apiToken.user_id} · ${apiToken.prefix}`}
      onClose={onClose}
      title={apiToken.name}
      wide
    >
      {error && <div className="inline-alert inline-alert--danger" role="alert">{error}</div>}
      <section className="settings-section">
        <div className="settings-section__heading">
          <div className="settings-section__icon"><Icon name="pulse" /></div>
          <div><h3>输出令牌额度</h3><p>额度包含已结算用量和当前在途请求的预留量。</p></div>
        </div>
        <form className="channel-form" onSubmit={submitQuota}>
          <div className="segmented-control" role="group" aria-label="额度更新模式">
            <button aria-pressed={quotaMode === 'unlimited'} className={quotaMode === 'unlimited' ? 'is-active' : ''} onClick={() => setQuotaMode('unlimited')} type="button">无限额度</button>
            <button aria-pressed={quotaMode === 'limited'} className={quotaMode === 'limited' ? 'is-active' : ''} onClick={() => setQuotaMode('limited')} type="button">有限额度</button>
          </div>
          {quotaMode === 'limited' && (
            <label className="field">
              <span>额度上限</span>
              <input
                aria-label="新的输出 Token 额度上限"
                defaultValue={apiToken.output_token_limit ?? ''}
                max="9000000000000000"
                min="1"
                name="output_token_limit"
                required
                type="number"
              />
              <small>不得低于已用 {formatNumber(apiToken.output_tokens_used)} 与预留 {formatNumber(apiToken.output_tokens_reserved)} 之和。</small>
            </label>
          )}
          <div className="settings-section__actions">
            <button className="button button--secondary" disabled={busy || apiToken.status === 'revoked'} type="submit">
              {operation === 'quota' ? '正在保存…' : '保存额度'}
            </button>
          </div>
        </form>
      </section>
      <section className="settings-section settings-section--danger">
        <div className="settings-section__heading">
          <div className="settings-section__icon"><Icon name="shield" /></div>
          <div><h3>撤销令牌</h3><p>撤销不可恢复，所有使用这条完整令牌的调用会立即失败。</p></div>
        </div>
        <div className="settings-section__actions">
          <button className="button button--danger-soft" disabled={busy || apiToken.status === 'revoked'} onClick={revoke} type="button">
            {apiToken.status === 'revoked' ? '令牌已撤销' : operation === 'revoke' ? '正在撤销…' : '永久撤销令牌'}
          </button>
        </div>
      </section>
    </Modal>
  )
}

function QuotaSummary({ apiToken }: { apiToken: ApiToken }) {
  if (apiToken.output_token_limit === null) {
    return <div className="quota-summary"><strong>无限额度</strong><small>已用 {formatNumber(apiToken.output_tokens_used)}</small></div>
  }
  const consumed = apiToken.output_tokens_used + apiToken.output_tokens_reserved
  const percentage = Math.min(100, (consumed / apiToken.output_token_limit) * 100)
  return (
    <div className="quota-summary">
      <span><strong>{formatNumber(apiToken.output_tokens_remaining ?? 0)}</strong> 剩余</span>
      <span className="quota-bar" aria-label={`额度已占用 ${percentage.toFixed(0)}%`}><i style={{ width: `${percentage}%` }} /></span>
      <small>已用 {formatNumber(apiToken.output_tokens_used)} · 预留 {formatNumber(apiToken.output_tokens_reserved)} · 上限 {formatNumber(apiToken.output_token_limit)}</small>
    </div>
  )
}

export function AccessControlPage({ controller, currentUserID }: AccessControlPageProps) {
  const [tab, setTab] = useState<AccessTab>('users')
  const [userQuery, setUserQuery] = useState('')
  const [userRole, setUserRole] = useState<'all' | User['role']>('all')
  const [userStatus, setUserStatusFilter] = useState<'all' | User['status']>('all')
  const [tokenQuery, setTokenQuery] = useState('')
  const [tokenOwner, setTokenOwner] = useState('all')
  const [tokenStatus, setTokenStatus] = useState<'all' | ApiToken['status']>('all')
  const [createUserOpen, setCreateUserOpen] = useState(false)
  const [createTokenOpen, setCreateTokenOpen] = useState(false)
  const [createdToken, setCreatedToken] = useState<CreatedApiToken | null>(null)
  const [managedTokenID, setManagedTokenID] = useState<string | null>(null)
  const [operationError, setOperationError] = useState<string | null>(null)
  const [notice, setNotice] = useState<string | null>(null)

  useEffect(() => {
    if (!notice) return
    const timeout = window.setTimeout(() => setNotice(null), 4_000)
    return () => window.clearTimeout(timeout)
  }, [notice])

  const usersByID = useMemo(
    () => new Map(controller.users.map((user) => [user.id, user])),
    [controller.users],
  )
  const filteredUsers = useMemo(() => {
    const query = userQuery.trim().toLocaleLowerCase('zh-CN')
    return controller.users.filter((user) =>
      (query === '' || user.email.toLocaleLowerCase('zh-CN').includes(query)) &&
      (userRole === 'all' || user.role === userRole) &&
      (userStatus === 'all' || user.status === userStatus))
  }, [controller.users, userQuery, userRole, userStatus])
  const filteredTokens = useMemo(() => {
    const query = tokenQuery.trim().toLocaleLowerCase('zh-CN')
    return controller.apiTokens.filter((apiToken) =>
      (query === '' || apiToken.name.toLocaleLowerCase('zh-CN').includes(query) || apiToken.prefix.toLowerCase().includes(query)) &&
      (tokenOwner === 'all' || apiToken.user_id === tokenOwner) &&
      (tokenStatus === 'all' || apiToken.status === tokenStatus))
  }, [controller.apiTokens, tokenOwner, tokenQuery, tokenStatus])
  const managedToken = managedTokenID
    ? controller.apiTokens.find((apiToken) => apiToken.id === managedTokenID) ?? null
    : null

  const toggleUser = async (user: User) => {
    const status = user.status === 'active' ? 'disabled' : 'active'
    setOperationError(null)
    try {
      await controller.setUserStatus(user, status)
      setNotice(status === 'active' ? `${user.email} 已启用` : `${user.email} 已停用`)
    } catch (requestError) {
      setOperationError(accessErrorMessage(requestError))
    }
  }

  if (controller.loading && controller.fetchedAt === null) {
    return <div className="channel-loading" aria-label="正在加载访问控制数据"><span className="skeleton skeleton--summary" /><span className="skeleton skeleton--channel-table" /></div>
  }
  if (controller.error && controller.fetchedAt === null) {
    return (
      <section className="empty-state empty-state--error" role="alert">
        <Icon name="shield" size={24} /><h2>访问控制数据加载失败</h2><p>{controller.error}</p>
        <button className="button button--primary" onClick={controller.refresh} type="button">重新加载</button>
      </section>
    )
  }

  const activeUsers = controller.users.filter((user) => user.status === 'active').length
  const activeTokens = controller.apiTokens.filter(activeApiToken).length
  const limitedTokens = controller.apiTokens.filter((apiToken) => apiToken.output_token_limit !== null).length

  return (
    <>
      {(controller.error || operationError) && <div className="page-alert" role="alert">{operationError ?? controller.error}</div>}
      <section className="channel-summary-grid" aria-label="访问控制汇总">
        <article className="channel-summary-card"><span>后台用户</span><strong>{controller.users.length}</strong><small>全部身份账号</small></article>
        <article className="channel-summary-card channel-summary-card--active"><span>启用用户</span><strong>{activeUsers}</strong><small>当前可以认证</small></article>
        <article className="channel-summary-card"><span>活动令牌</span><strong>{activeTokens}</strong><small>未撤销且未过期</small></article>
        <article className="channel-summary-card"><span>有限额度</span><strong>{limitedTokens}</strong><small>配置输出上限</small></article>
      </section>

      <section className="resource-directory">
        <header className="resource-directory__header">
          <div><p className="eyebrow">IDENTITY & ACCESS</p><h2>访问控制</h2><p>管理后台身份和下游应用凭据。</p></div>
          <button className="button button--primary" onClick={() => tab === 'users' ? setCreateUserOpen(true) : setCreateTokenOpen(true)} type="button">
            <Icon name="plus" size={16} />{tab === 'users' ? '创建用户' : '创建令牌'}
          </button>
        </header>
        <div className="resource-tabs" role="tablist" aria-label="访问控制资源">
          <button aria-selected={tab === 'users'} className={tab === 'users' ? 'is-active' : ''} onClick={() => setTab('users')} role="tab" type="button">用户 <span>{controller.users.length}</span></button>
          <button aria-selected={tab === 'tokens'} className={tab === 'tokens' ? 'is-active' : ''} onClick={() => setTab('tokens')} role="tab" type="button">API 令牌 <span>{controller.apiTokens.length}</span></button>
        </div>

        {tab === 'users' ? (
          <>
            <div className="channel-filters">
              <label className="search-field"><Icon name="search" size={16} /><span className="sr-only">搜索用户</span><input aria-label="搜索用户" onChange={(event) => setUserQuery(event.target.value)} placeholder="搜索邮箱" type="search" value={userQuery} /></label>
              <label className="compact-select"><span>角色</span><select onChange={(event) => setUserRole(event.target.value as typeof userRole)} value={userRole}><option value="all">全部角色</option><option value="admin">管理员</option><option value="operator">操作员</option></select></label>
              <label className="compact-select"><span>状态</span><select onChange={(event) => setUserStatusFilter(event.target.value as typeof userStatus)} value={userStatus}><option value="all">全部状态</option><option value="active">已启用</option><option value="disabled">已停用</option></select></label>
              <span className="filter-result">显示 {filteredUsers.length} / {controller.users.length}</span>
            </div>
            {filteredUsers.length === 0 ? <div className="directory-empty"><h3>没有符合条件的用户</h3><p>调整筛选条件或创建新的后台用户。</p></div> : (
              <div className="channel-table-scroll"><table className="channel-table resource-table"><thead><tr><th>用户</th><th>角色</th><th>状态</th><th>创建时间</th><th>操作</th></tr></thead><tbody>
                {filteredUsers.map((user) => {
                  const current = user.id === currentUserID
                  const pending = controller.pending[`user:${user.id}`]
                  return <tr key={user.id}><td data-label="用户"><div className="resource-identity"><span className="account__avatar" aria-hidden="true">{user.email.charAt(0).toUpperCase()}</span><div><strong>{user.email}</strong><code>{user.id}</code></div></div></td><td data-label="角色"><span className={`role-badge role-badge--${user.role}`}>{user.role === 'admin' ? '管理员' : '操作员'}</span></td><td data-label="状态"><span className={`status-badge status-badge--${user.status === 'active' ? 'active' : 'disabled'}`}><i />{user.status === 'active' ? '已启用' : '已停用'}</span></td><td data-label="创建时间"><time dateTime={user.created_at}>{formatDate(user.created_at)}</time></td><td data-label="操作"><button className={`button button--small ${user.status === 'active' ? 'button--danger-soft' : 'button--success-soft'}`} disabled={current || pending !== undefined} onClick={() => toggleUser(user)} type="button">{current ? '当前账号' : pending ? '正在更新…' : user.status === 'active' ? '停用' : '启用'}</button></td></tr>
                })}
              </tbody></table></div>
            )}
          </>
        ) : (
          <>
            <div className="channel-filters">
              <label className="search-field"><Icon name="search" size={16} /><span className="sr-only">搜索 API 令牌</span><input aria-label="搜索 API 令牌" onChange={(event) => setTokenQuery(event.target.value)} placeholder="搜索名称或前缀" type="search" value={tokenQuery} /></label>
              <label className="compact-select"><span>所属用户</span><select onChange={(event) => setTokenOwner(event.target.value)} value={tokenOwner}><option value="all">全部用户</option>{controller.users.map((user) => <option key={user.id} value={user.id}>{user.email}</option>)}</select></label>
              <label className="compact-select"><span>状态</span><select onChange={(event) => setTokenStatus(event.target.value as typeof tokenStatus)} value={tokenStatus}><option value="all">全部状态</option><option value="active">活动</option><option value="revoked">已撤销</option></select></label>
              <span className="filter-result">显示 {filteredTokens.length} / {controller.apiTokens.length}</span>
            </div>
            {filteredTokens.length === 0 ? <div className="directory-empty"><h3>没有符合条件的 API 令牌</h3><p>调整筛选条件或为启用用户创建令牌。</p></div> : (
              <div className="channel-table-scroll"><table className="channel-table resource-table resource-table--tokens"><thead><tr><th>令牌</th><th>所属用户</th><th>状态</th><th>额度</th><th>最近使用</th><th>操作</th></tr></thead><tbody>
                {filteredTokens.map((apiToken) => <tr key={apiToken.id}><td data-label="令牌"><div className="token-identity"><strong>{apiToken.name}</strong><code>{apiToken.prefix}</code><small>创建于 {formatDate(apiToken.created_at)}</small></div></td><td data-label="所属用户"><span className="owner-email">{usersByID.get(apiToken.user_id)?.email ?? apiToken.user_id}</span></td><td data-label="状态"><span className={`status-badge status-badge--${activeApiToken(apiToken) ? 'active' : 'disabled'}`}><i />{apiToken.status === 'revoked' ? '已撤销' : activeApiToken(apiToken) ? '活动' : '已过期'}</span>{apiToken.expires_at && <small className="cell-note">失效于 {formatDate(apiToken.expires_at)}</small>}</td><td data-label="额度"><QuotaSummary apiToken={apiToken} /></td><td data-label="最近使用">{formatDate(apiToken.last_used_at)}</td><td data-label="操作"><button aria-label={`管理 ${apiToken.name}`} className="button button--small button--secondary" disabled={controller.pending[`token:${apiToken.id}`] !== undefined} onClick={() => setManagedTokenID(apiToken.id)} type="button"><Icon name="settings" size={15} />管理</button></td></tr>)}
              </tbody></table></div>
            )}
          </>
        )}
      </section>

      {createUserOpen && <CreateUserDialog controller={controller} onClose={() => setCreateUserOpen(false)} onCreated={(user) => { setCreateUserOpen(false); setNotice(`${user.email} 已创建`) }} />}
      {createTokenOpen && <CreateTokenDialog controller={controller} onClose={() => setCreateTokenOpen(false)} onCreated={(created) => { setCreateTokenOpen(false); setCreatedToken(created); setNotice(`${created.api_token.name} 已创建`) }} />}
      {createdToken && <TokenSecretDialog created={createdToken} onClose={() => setCreatedToken(null)} />}
      {managedToken && <ManageTokenDialog apiToken={managedToken} controller={controller} owner={usersByID.get(managedToken.user_id)} onClose={() => setManagedTokenID(null)} onSuccess={setNotice} />}
      {notice && <div className="toast" role="status"><Icon name="check" size={17} />{notice}</div>}
    </>
  )
}
