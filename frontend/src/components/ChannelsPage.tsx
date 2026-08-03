import { useEffect, useMemo, useRef, useState, type FormEvent } from 'react'
import type {
  CreateProviderChannelInput,
  ProviderChannel,
  ProviderKind,
  ProviderModel,
} from '../api/types'
import { channelErrorMessage, type ChannelsController } from '../channels/useChannels'
import { Icon } from './Icon'
import { Modal } from './Modal'

type ChannelsPageProps = {
  controller: ChannelsController
}

type ProviderFilter = 'all' | ProviderKind
type StatusFilter = 'all' | ProviderChannel['status']

const providerDetails: Record<ProviderKind, { label: string; baseURL: string }> = {
  openai: { label: 'OpenAI', baseURL: 'https://api.openai.com/v1' },
  anthropic: { label: 'Anthropic', baseURL: 'https://api.anthropic.com/v1' },
  gemini: { label: 'Gemini', baseURL: 'https://generativelanguage.googleapis.com/v1beta' },
}

function formatDate(value: string): string {
  return new Intl.DateTimeFormat('zh-CN', {
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    hour12: false,
  }).format(new Date(value))
}

function CreateChannelDialog({
  controller,
  onClose,
  onCreated,
}: {
  controller: ChannelsController
  onClose: () => void
  onCreated: (channel: ProviderChannel) => void
}) {
  const [provider, setProvider] = useState<ProviderKind>('openai')
  const [baseURL, setBaseURL] = useState(providerDetails.openai.baseURL)
  const [error, setError] = useState<string | null>(null)
  const busy = controller.pending.create === 'create'

  const changeProvider = (next: ProviderKind) => {
    const previousDefault = providerDetails[provider].baseURL
    setProvider(next)
    setBaseURL((current) => current === previousDefault ? providerDetails[next].baseURL : current)
  }

  const submit = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    const form = event.currentTarget
    const data = new FormData(form)
    const credentialInput = form.elements.namedItem('credential') as HTMLInputElement
    const input: CreateProviderChannelInput = {
      name: String(data.get('name') ?? ''),
      provider,
      base_url: baseURL,
      credential: String(data.get('credential') ?? ''),
      status: data.get('active') === 'on' ? 'active' : 'disabled',
      priority: Number(data.get('priority')),
      weight: Number(data.get('weight')),
    }
    setError(null)
    try {
      const channel = await controller.create(input)
      credentialInput.value = ''
      onCreated(channel)
    } catch (requestError) {
      credentialInput.value = ''
      credentialInput.focus()
      setError(channelErrorMessage(requestError))
    }
  }

  return (
    <Modal
      busy={busy}
      description="新渠道默认停用。确认地址和凭据后，再决定是否让它参与流量路由。"
      onClose={onClose}
      title="创建服务商渠道"
      wide
    >
      <form className="channel-form" onSubmit={submit}>
        {error && <div className="inline-alert inline-alert--danger" role="alert">{error}</div>}
        <div className="form-grid form-grid--two">
          <label className="field">
            <span>渠道名称</span>
            <input autoFocus data-modal-autofocus="" maxLength={80} name="name" placeholder="例如：OpenAI 主线路" required />
            <small>用于后台识别，同名渠道不区分大小写。</small>
          </label>
          <label className="field">
            <span>服务商协议</span>
            <select
              name="provider"
              onChange={(event) => changeProvider(event.target.value as ProviderKind)}
              value={provider}
            >
              {(Object.keys(providerDetails) as ProviderKind[]).map((kind) => (
                <option key={kind} value={kind}>{providerDetails[kind].label}</option>
              ))}
            </select>
            <small>决定请求转换与上游认证方式。</small>
          </label>
        </div>

        <label className="field">
          <span>API 基础地址</span>
          <input
            inputMode="url"
            name="base_url"
            onChange={(event) => setBaseURL(event.target.value)}
            required
            type="url"
            value={baseURL}
          />
          <small>必须是公网 HTTPS 根地址；本机、内网、凭据、查询参数和片段都会被拒绝。</small>
        </label>

        <label className="field">
          <span>上游凭据</span>
          <input
            autoComplete="new-password"
            maxLength={4096}
            minLength={8}
            name="credential"
            placeholder="只在本次提交中使用"
            required
            spellCheck={false}
            type="password"
          />
          <small>凭据会由服务端加密保存，提交后无法从后台读取。</small>
        </label>

        <div className="form-grid form-grid--two">
          <label className="field">
            <span>路由优先级</span>
            <input defaultValue="100" max="1000" min="0" name="priority" required type="number" />
            <small>0–1000，数值越小越优先。</small>
          </label>
          <label className="field">
            <span>相对权重</span>
            <input defaultValue="100" max="1000" min="1" name="weight" required type="number" />
            <small>1–1000，同优先级内按权重选择。</small>
          </label>
        </div>

        <label className="switch-field">
          <input name="active" type="checkbox" />
          <span className="switch-field__control" aria-hidden="true" />
          <span>
            <strong>创建后立即启用</strong>
            <small>建议先保持停用，完成配置检查后再接入流量。</small>
          </span>
        </label>

        <footer className="modal__actions">
          <button className="button button--secondary" disabled={busy} onClick={onClose} type="button">取消</button>
          <button className="button button--primary" disabled={busy} type="submit">
            <Icon name="plus" size={16} />
            {busy ? '正在创建…' : '创建渠道'}
          </button>
        </footer>
      </form>
    </Modal>
  )
}

function ManageChannelDialog({
  channel,
  controller,
  onClose,
  onSuccess,
}: {
  channel: ProviderChannel
  controller: ChannelsController
  onClose: () => void
  onSuccess: (message: string) => void
}) {
  const [routingError, setRoutingError] = useState<string | null>(null)
  const [credentialError, setCredentialError] = useState<string | null>(null)
  const [modelError, setModelError] = useState<string | null>(null)
  const [models, setModels] = useState<ProviderModel[] | null>(null)
  const modelRequestRef = useRef<AbortController | null>(null)
  const operation = controller.pending[channel.id]
  const busy = operation !== undefined

  useEffect(() => () => modelRequestRef.current?.abort(), [])

  const submitRouting = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    const data = new FormData(event.currentTarget)
    setRoutingError(null)
    try {
      await controller.updateRouting(channel, Number(data.get('priority')), Number(data.get('weight')))
      onSuccess('路由策略已更新')
    } catch (requestError) {
      setRoutingError(channelErrorMessage(requestError))
    }
  }

  const submitCredential = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    const form = event.currentTarget
    const input = form.elements.namedItem('credential') as HTMLInputElement
    const credential = input.value
    setCredentialError(null)
    try {
      await controller.rotateCredential(channel, credential)
      input.value = ''
      onSuccess('上游凭据已安全轮换')
    } catch (requestError) {
      input.value = ''
      input.focus()
      setCredentialError(channelErrorMessage(requestError))
    }
  }

  const loadModels = async () => {
    modelRequestRef.current?.abort()
    const requestController = new AbortController()
    modelRequestRef.current = requestController
    setModelError(null)
    setModels(null)
    try {
      setModels(await controller.discoverModels(channel, requestController.signal))
    } catch (requestError) {
      if (requestError instanceof DOMException && requestError.name === 'AbortError') {
        return
      }
      setModelError(channelErrorMessage(requestError))
    } finally {
      if (modelRequestRef.current === requestController) {
        modelRequestRef.current = null
      }
    }
  }

  return (
    <Modal
      busy={busy}
      description={`${providerDetails[channel.provider].label} · ${channel.base_url}`}
      onClose={onClose}
      title={channel.name}
      wide
    >
      <div className="channel-identity">
        <div>
          <span>渠道标识</span>
          <code>{channel.id}</code>
        </div>
        <span className={`status-badge status-badge--${channel.status}`}>
          <i />{channel.status === 'active' ? '已启用' : '已停用'}
        </span>
      </div>

      <section className="settings-section">
        <div className="settings-section__heading">
          <div className="settings-section__icon"><Icon name="pulse" /></div>
          <div>
            <h3>路由策略</h3>
            <p>优先级和权重会作为一个整体更新。</p>
          </div>
        </div>
        <form className="channel-form" key={`${channel.priority}-${channel.weight}`} onSubmit={submitRouting}>
          {routingError && <div className="inline-alert inline-alert--danger" role="alert">{routingError}</div>}
          <div className="form-grid form-grid--two">
            <label className="field">
              <span>优先级</span>
              <input defaultValue={channel.priority} max="1000" min="0" name="priority" required type="number" />
            </label>
            <label className="field">
              <span>相对权重</span>
              <input defaultValue={channel.weight} max="1000" min="1" name="weight" required type="number" />
            </label>
          </div>
          <div className="settings-section__actions">
            <button className="button button--secondary" disabled={busy} type="submit">
              {operation === 'routing' ? '正在保存…' : '保存路由配置'}
            </button>
          </div>
        </form>
      </section>

      <section className="settings-section">
        <div className="settings-section__heading">
          <div className="settings-section__icon"><Icon name="key" /></div>
          <div>
            <h3>轮换上游凭据</h3>
            <p>当前凭据{channel.credential_configured ? '已配置' : '尚未配置'}，后台不会显示旧值。</p>
          </div>
        </div>
        <form className="channel-form" onSubmit={submitCredential}>
          {credentialError && <div className="inline-alert inline-alert--danger" role="alert">{credentialError}</div>}
          <label className="field">
            <span>新凭据</span>
            <input
              autoComplete="new-password"
              maxLength={4096}
              minLength={8}
              name="credential"
              placeholder="输入新凭据，提交后立即清空"
              required
              spellCheck={false}
              type="password"
            />
          </label>
          <div className="settings-section__actions">
            <button className="button button--secondary" disabled={busy} type="submit">
              {operation === 'credential' ? '正在轮换…' : '轮换凭据'}
            </button>
          </div>
        </form>
      </section>

      <section className="settings-section">
        <div className="settings-section__heading">
          <div className="settings-section__icon"><Icon name="activity" /></div>
          <div>
            <h3>可用模型</h3>
            <p>
              {channel.provider === 'openai'
                ? '从当前启用渠道实时读取，不在网关内缓存。'
                : '该协议通过请求模型前缀选择，不使用 OpenAI 模型发现接口。'}
            </p>
          </div>
        </div>
        {modelError && <div className="inline-alert inline-alert--danger" role="alert">{modelError}</div>}
        {channel.provider === 'openai' && (
          <>
            <div className="settings-section__actions settings-section__actions--start">
              <button
                className="button button--secondary"
                disabled={busy || channel.status !== 'active'}
                onClick={loadModels}
                type="button"
              >
                <Icon name="refresh" size={15} />
                {operation === 'models' ? '正在读取…' : '读取可用模型'}
              </button>
              {channel.status !== 'active' && <small>启用渠道后才能读取模型。</small>}
            </div>
            {models && (
              <div className="model-list" aria-label="可用模型列表">
                {models.length === 0
                  ? <p>上游没有返回可用模型。</p>
                  : models.map((model) => <code key={model.id}>{model.id}</code>)}
              </div>
            )}
          </>
        )}
      </section>
    </Modal>
  )
}

export function ChannelsPage({ controller }: ChannelsPageProps) {
  const [query, setQuery] = useState('')
  const [provider, setProvider] = useState<ProviderFilter>('all')
  const [status, setStatus] = useState<StatusFilter>('all')
  const [createOpen, setCreateOpen] = useState(false)
  const [managedID, setManagedID] = useState<string | null>(null)
  const [operationError, setOperationError] = useState<string | null>(null)
  const [notice, setNotice] = useState<string | null>(null)

  const managedChannel = managedID
    ? controller.channels.find((channel) => channel.id === managedID) ?? null
    : null

  useEffect(() => {
    if (!notice) {
      return
    }
    const timeout = window.setTimeout(() => setNotice(null), 3200)
    return () => window.clearTimeout(timeout)
  }, [notice])

  const filteredChannels = useMemo(() => {
    const normalizedQuery = query.trim().toLocaleLowerCase('zh-CN')
    return controller.channels.filter((channel) => {
      const matchesQuery = normalizedQuery === '' ||
        channel.name.toLocaleLowerCase('zh-CN').includes(normalizedQuery) ||
        channel.base_url.toLocaleLowerCase('zh-CN').includes(normalizedQuery)
      return matchesQuery &&
        (provider === 'all' || channel.provider === provider) &&
        (status === 'all' || channel.status === status)
    })
  }, [controller.channels, provider, query, status])

  const activeCount = controller.channels.filter((channel) => channel.status === 'active').length
  const credentialCount = controller.channels.filter((channel) => channel.credential_configured).length
  const hasFilters = query !== '' || provider !== 'all' || status !== 'all'

  const toggleStatus = async (channel: ProviderChannel) => {
    const nextStatus = channel.status === 'active' ? 'disabled' : 'active'
    setOperationError(null)
    try {
      await controller.setStatus(channel, nextStatus)
      setNotice(nextStatus === 'active' ? `${channel.name} 已启用` : `${channel.name} 已停用`)
    } catch (requestError) {
      setOperationError(channelErrorMessage(requestError))
    }
  }

  if (controller.loading) {
    return (
      <div className="channels-loading" role="status">
        <div className="channel-summary-grid">
          {[0, 1, 2, 3].map((item) => <div className="skeleton skeleton--summary" key={item} />)}
        </div>
        <div className="skeleton skeleton--channel-table" />
        <span className="sr-only">正在加载渠道列表</span>
      </div>
    )
  }

  if (controller.error && controller.fetchedAt === null) {
    return (
      <section className="dashboard-error channel-load-error" role="alert">
        <div><span>!</span></div>
        <h2>渠道列表暂时无法加载</h2>
        <p>{controller.error}</p>
        <button className="button button--secondary" onClick={controller.refresh} type="button">重新加载</button>
      </section>
    )
  }

  return (
    <div className="channels-page">
      {controller.error && <div className="inline-alert inline-alert--danger" role="alert">{controller.error}</div>}
      {operationError && <div className="inline-alert inline-alert--danger" role="alert">{operationError}</div>}

      <section className="channel-summary-grid" aria-label="渠道汇总">
        <article className="channel-summary-card">
          <span>全部渠道</span>
          <strong>{controller.channels.length}</strong>
          <small>已接入的上游连接</small>
        </article>
        <article className="channel-summary-card channel-summary-card--active">
          <span>启用渠道</span>
          <strong>{activeCount}</strong>
          <small>当前可进入路由候选</small>
        </article>
        <article className="channel-summary-card">
          <span>凭据就绪</span>
          <strong>{credentialCount}</strong>
          <small>仅展示配置状态</small>
        </article>
        <article className="channel-summary-card channel-summary-card--providers">
          <span>协议分布</span>
          <div className="channel-provider-counts">
            {(Object.keys(providerDetails) as ProviderKind[]).map((kind) => (
              <span key={kind}>
                <i className={`provider-mark provider-mark--${kind}`} />
                {providerDetails[kind].label}
                <strong>{controller.channels.filter((channel) => channel.provider === kind).length}</strong>
              </span>
            ))}
          </div>
        </article>
      </section>

      <section className="channel-directory">
        <header className="channel-directory__header">
          <div>
            <p className="eyebrow">PROVIDER DIRECTORY</p>
            <h2>上游渠道</h2>
            <p>管理连接状态、路由顺序和加密凭据。</p>
          </div>
          <button className="button button--primary" onClick={() => setCreateOpen(true)} type="button">
            <Icon name="plus" size={16} />创建渠道
          </button>
        </header>

        <div className="channel-filters">
          <label className="search-field">
            <span className="sr-only">搜索渠道</span>
            <Icon name="search" size={16} />
            <input
              onChange={(event) => setQuery(event.target.value)}
              placeholder="搜索名称或基础地址"
              type="search"
              value={query}
            />
          </label>
          <label className="compact-select">
            <span>服务商</span>
            <select onChange={(event) => setProvider(event.target.value as ProviderFilter)} value={provider}>
              <option value="all">全部服务商</option>
              {(Object.keys(providerDetails) as ProviderKind[]).map((kind) => (
                <option key={kind} value={kind}>{providerDetails[kind].label}</option>
              ))}
            </select>
          </label>
          <label className="compact-select">
            <span>状态</span>
            <select onChange={(event) => setStatus(event.target.value as StatusFilter)} value={status}>
              <option value="all">全部状态</option>
              <option value="active">已启用</option>
              <option value="disabled">已停用</option>
            </select>
          </label>
          <span className="filter-result">显示 {filteredChannels.length} / {controller.channels.length}</span>
          {hasFilters && (
            <button
              className="text-button"
              onClick={() => { setQuery(''); setProvider('all'); setStatus('all') }}
              type="button"
            >
              清除筛选
            </button>
          )}
        </div>

        {controller.channels.length === 0 ? (
          <div className="channel-empty">
            <span><Icon name="channels" size={24} /></span>
            <h3>还没有服务商渠道</h3>
            <p>创建第一条渠道并安全保存上游凭据，默认不会立即接收流量。</p>
            <button className="button button--primary" onClick={() => setCreateOpen(true)} type="button">创建第一条渠道</button>
          </div>
        ) : filteredChannels.length === 0 ? (
          <div className="channel-empty channel-empty--compact">
            <h3>没有匹配的渠道</h3>
            <p>尝试调整名称、服务商或状态筛选。</p>
            <button className="text-button" onClick={() => { setQuery(''); setProvider('all'); setStatus('all') }} type="button">清除全部筛选</button>
          </div>
        ) : (
          <div className="channel-table-scroll">
            <table className="channel-table">
              <thead>
                <tr>
                  <th>渠道</th>
                  <th>状态</th>
                  <th>路由策略</th>
                  <th>凭据</th>
                  <th>更新时间</th>
                  <th><span className="sr-only">操作</span></th>
                </tr>
              </thead>
              <tbody>
                {filteredChannels.map((channel) => {
                  const pending = controller.pending[channel.id]
                  return (
                    <tr key={channel.id}>
                      <td data-label="渠道">
                        <div className="channel-name">
                          <span className={`provider-logo provider-logo--${channel.provider}`} aria-hidden="true">
                            {providerDetails[channel.provider].label.charAt(0)}
                          </span>
                          <div>
                            <strong>{channel.name}</strong>
                            <span>{providerDetails[channel.provider].label} · {channel.base_url}</span>
                          </div>
                        </div>
                      </td>
                      <td data-label="状态">
                        <span className={`status-badge status-badge--${channel.status}`}>
                          <i />{channel.status === 'active' ? '已启用' : '已停用'}
                        </span>
                      </td>
                      <td data-label="路由策略">
                        <div className="routing-values">
                          <span>优先级 <strong>{channel.priority}</strong></span>
                          <span>权重 <strong>{channel.weight}</strong></span>
                        </div>
                      </td>
                      <td data-label="凭据">
                        <span className={`credential-state${channel.credential_configured ? ' credential-state--ready' : ''}`}>
                          <Icon name={channel.credential_configured ? 'check' : 'close'} size={14} />
                          {channel.credential_configured ? '已配置' : '未配置'}
                        </span>
                      </td>
                      <td data-label="更新时间"><time dateTime={channel.updated_at}>{formatDate(channel.updated_at)}</time></td>
                      <td data-label="操作">
                        <div className="channel-row-actions">
                          <button
                            className={`button button--small ${channel.status === 'active' ? 'button--danger-soft' : 'button--success-soft'}`}
                            disabled={pending !== undefined}
                            onClick={() => toggleStatus(channel)}
                            type="button"
                          >
                            {pending === 'status'
                              ? '处理中…'
                              : channel.status === 'active' ? '停用' : '启用'}
                          </button>
                          <button
                            aria-label={`管理 ${channel.name}`}
                            className="icon-button"
                            disabled={pending !== undefined}
                            onClick={() => setManagedID(channel.id)}
                            type="button"
                          >
                            <Icon name="settings" size={16} />
                          </button>
                        </div>
                      </td>
                    </tr>
                  )
                })}
              </tbody>
            </table>
          </div>
        )}
      </section>

      {createOpen && (
        <CreateChannelDialog
          controller={controller}
          onClose={() => setCreateOpen(false)}
          onCreated={(channel) => {
            setCreateOpen(false)
            setNotice(`${channel.name} 已创建`)
          }}
        />
      )}
      {managedChannel && (
        <ManageChannelDialog
          channel={managedChannel}
          controller={controller}
          onClose={() => setManagedID(null)}
          onSuccess={setNotice}
        />
      )}
      {notice && (
        <div className="toast" role="status">
          <span><Icon name="check" size={16} /></span>{notice}
        </div>
      )}
    </div>
  )
}
