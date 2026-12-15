import { useEffect, useRef, useState } from 'react'
import { toast } from 'sonner'
import { ExternalLink, Loader2 } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Textarea } from '@/components/ui/textarea'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Field } from '@/components/fields'
import { api, ApiError } from '@/lib/api'

type OAuthStartResp = { engine: string; session_id: string; auth_url: string; expires_in: number; site?: string }

/** OAuth 授权链接展示块（codex / workbuddy 等共用）。 */
function OAuthLinkBlock({ engine, url, onExpired }: { engine: string; url: string; onExpired?: () => void }) {
  return (
    <div className="space-y-2 rounded-md border bg-muted/30 p-3">
      <div className="flex items-center justify-between gap-2">
        <span className="text-[12px] font-medium">第 1 步：打开授权页面并登录</span>
        <Button type="button" variant="outline" size="sm" onClick={() => window.open(url, '_blank')}>
          <ExternalLink /> 打开授权页面
        </Button>
      </div>
      <Input readOnly value={url} className="font-mono text-[11px]" onFocus={(e) => e.currentTarget.select()} />
      {engine === 'teleagent' && (
        <p className="text-[11px] leading-relaxed text-muted-foreground">
          登录完成后会自动跳到 TeleAgent 主界面，token 存在 Cookie 的 <code>x-token</code> 里：按 F12 打开开发者工具 → 应用/存储 → Cookie → agent.teleai.com.cn，复制 <code>x-token</code> 的值，粘贴到下方输入框。
        </p>
      )}
      {engine !== 'workbuddy' && engine !== 'teleagent' && (
        <p className="text-[11px] leading-relaxed text-muted-foreground">
          登录并授权后，浏览器会跳转到一个 localhost 地址（页面可能打不开，属正常现象）。把地址栏的完整 URL 复制粘贴到下方输入框即可。
        </p>
      )}
      {engine === 'workbuddy' && (
        <p className="text-[11px] leading-relaxed text-muted-foreground">在打开的页面中扫码或登录 CodeBuddy 账号，本弹窗会自动检测授权结果。</p>
      )}
      {onExpired && (
        <button type="button" className="text-[11px] text-muted-foreground underline-offset-2 hover:underline" onClick={onExpired}>
          链接失效了？重新生成
        </button>
      )}
    </div>
  )
}

/** OAuth 授权链接式添加（codex）。 */
export function AddOAuthEngineDialog({
  engine,
  title,
  description,
  hint,
  open,
  onOpenChange,
  onDone,
}: {
  engine: 'codex'
  title: string
  description: string
  hint: string
  open: boolean
  onOpenChange: (o: boolean) => void
  onDone: () => void
}) {
  const [mode, setMode] = useState<'oauth' | 'paste'>('oauth')
  const [session, setSession] = useState<OAuthStartResp | null>(null)
  const [code, setCode] = useState('')
  const [pasteToken, setPasteToken] = useState('')
  const [pasteEmail, setPasteEmail] = useState('')
  const [label, setLabel] = useState('')
  const [busy, setBusy] = useState(false)

  useEffect(() => {
    if (!open) {
      setSession(null)
      setCode('')
      setPasteToken('')
      setPasteEmail('')
      setLabel('')
      setMode('oauth')
    }
  }, [open])

  const startAuthorize = async () => {
    setBusy(true)
    try {
      const resp = await api<OAuthStartResp>(`/admin/api/oauth/${engine}/authorize`, { method: 'POST', json: {} })
      setSession(resp)
      window.open(resp.auth_url, '_blank')
    } catch (e) {
      toast.error((e as Error).message)
    } finally {
      setBusy(false)
    }
  }

  const exchange = async (e: React.FormEvent) => {
    e.preventDefault()
    if (!session || !code.trim()) return
    setBusy(true)
    try {
      await api(`/admin/api/oauth/${engine}/exchange`, { method: 'POST', json: { session_id: session.session_id, code: code.trim(), label: label.trim(), email: pasteEmail.trim() } })
      toast.success('账号已添加，正在初始化')
      onOpenChange(false)
      onDone()
    } catch (err) {
      toast.error((err as Error).message)
    } finally {
      setBusy(false)
    }
  }

  const pasteSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (!pasteToken.trim()) return
    setBusy(true)
    try {
      await api('/admin/api/accounts', {
        method: 'POST',
        json: { engine, label: label.trim(), email: pasteEmail.trim(), credentials: { refresh_token: pasteToken.trim(), email: pasteEmail.trim() } },
      })
      toast.success('账号已添加，正在初始化')
      onOpenChange(false)
      onDone()
    } catch (err) {
      toast.error((err as Error).message)
    } finally {
      setBusy(false)
    }
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-[520px]">
        <div className="mb-2 flex gap-1 rounded-md bg-muted p-1 text-[12px]">
          <button type="button" className={`flex-1 rounded px-2 py-1 ${mode === 'oauth' ? 'bg-background shadow-sm font-medium' : 'text-muted-foreground'}`} onClick={() => setMode('oauth')}>
            OAuth 授权（推荐）
          </button>
          <button type="button" className={`flex-1 rounded px-2 py-1 ${mode === 'paste' ? 'bg-background shadow-sm font-medium' : 'text-muted-foreground'}`} onClick={() => setMode('paste')}>
            粘贴 refresh_token
          </button>
        </div>
        {mode === 'oauth' ? (
          <form onSubmit={exchange} className="space-y-4">
            <DialogHeader>
              <DialogTitle className="text-[15px]">{title}</DialogTitle>
              <DialogDescription className="text-[13px]">{description}</DialogDescription>
            </DialogHeader>
            {!session ? (
              <Button type="button" onClick={startAuthorize} disabled={busy} className="w-full">
                {busy ? <Loader2 className="animate-spin" /> : null} 生成授权链接
              </Button>
            ) : (
              <>
                <OAuthLinkBlock engine={engine} url={session.auth_url} onExpired={startAuthorize} />
                <Field label="第 2 步：粘贴回调 URL 或授权码" htmlFor={`oc-code-${engine}`}>
                  <Textarea
                    id={`oc-code-${engine}`}
                    rows={2}
                    required
                    autoFocus
                    spellCheck={false}
                    value={code}
                    onChange={(e) => setCode(e.target.value)}
                    className="font-mono text-[11px]"
                    placeholder="http://localhost:1455/auth/callback?code=...&state=... 或直接粘贴 code"
                  />
                </Field>
                <Field label="名称（可选）" htmlFor={`oc-label-${engine}`}>
                  <Input id={`oc-label-${engine}`} value={label} onChange={(e) => setLabel(e.target.value)} placeholder="留空使用账号邮箱" />
                </Field>
              </>
            )}
            <DialogFooter>
              <Button type="button" variant="outline" onClick={() => onOpenChange(false)}>
                取消
              </Button>
              <Button type="submit" disabled={busy || !session || !code.trim()}>
                完成授权
              </Button>
            </DialogFooter>
          </form>
        ) : (
          <form onSubmit={pasteSubmit} className="space-y-4">
            <DialogHeader>
              <DialogTitle className="text-[15px]">{title}</DialogTitle>
              <DialogDescription className="text-[13px]">{hint}</DialogDescription>
            </DialogHeader>
            <Field label="refresh_token" htmlFor={`pt-${engine}`}>
              <Textarea id={`pt-${engine}`} rows={3} required autoFocus spellCheck={false} value={pasteToken} onChange={(e) => setPasteToken(e.target.value)} className="font-mono text-[11px]" />
            </Field>
            <div className="grid gap-3 sm:grid-cols-2">
              <Field label="名称（可选）" htmlFor={`pt-label-${engine}`}>
                <Input id={`pt-label-${engine}`} value={label} onChange={(e) => setLabel(e.target.value)} placeholder="留空使用邮箱" />
              </Field>
              <Field label="邮箱（可选）" htmlFor={`pt-email-${engine}`}>
                <Input id={`pt-email-${engine}`} value={pasteEmail} onChange={(e) => setPasteEmail(e.target.value)} placeholder="user@example.com" />
              </Field>
            </div>
            <DialogFooter>
              <Button type="button" variant="outline" onClick={() => onOpenChange(false)}>
                取消
              </Button>
              <Button type="submit" disabled={busy}>
                添加
              </Button>
            </DialogFooter>
          </form>
        )}
      </DialogContent>
    </Dialog>
  )
}

/** GPT 账号添加弹窗（OAuth 授权 + 粘贴 refresh_token 双模式）。 */
export function AddCodexDialog(props: Omit<Parameters<typeof AddOAuthEngineDialog>[0], 'engine' | 'title' | 'description' | 'hint'>) {
  return (
    <AddOAuthEngineDialog
      {...props}
      engine="codex"
      title="添加 GPT 账号"
      description="登录 ChatGPT 账号并授权后，把浏览器跳转的 localhost 地址完整粘贴回来；也可以直接粘贴 Codex CLI 的 refresh_token。"
      hint="从 Codex CLI 的 ~/.codex/auth.json 中复制 refresh_token 字段。"
    />
  )
}

/** WorkBuddy：设备授权轮询（扫码/浏览器登录后自动入池）。 */
export function AddWorkBuddyDialog({ open, onOpenChange, onDone, edition = 'workbuddy' }: { open: boolean; onOpenChange: (o: boolean) => void; onDone: () => void; edition?: 'workbuddy' | 'workbuddy-ai' }) {
  const [session, setSession] = useState<OAuthStartResp | null>(null)
  const [pasteToken, setPasteToken] = useState('')
  const [label, setLabel] = useState('')
  // 发行版：两个 build 的登录入口、模型目录、计费都不同，入池前必须选对。
  const [site, setSite] = useState(edition)
  const [busy, setBusy] = useState(false)
  const [polling, setPolling] = useState(false)
  const [expired, setExpired] = useState(false)
  const timer = useRef<ReturnType<typeof setTimeout> | null>(null)
  const generation = useRef(0)
  const request = useRef<AbortController | null>(null)
  const labelRef = useRef(label)
  labelRef.current = label

  const cancelPoll = () => {
    generation.current += 1
    if (timer.current) clearTimeout(timer.current)
    timer.current = null
    request.current?.abort()
    request.current = null
  }

  useEffect(() => {
    if (!open) {
      setSession(null)
      setPasteToken('')
      setLabel('')
      setSite(edition)
      setPolling(false)
      setBusy(false)
      setExpired(false)
    }
    return cancelPoll
  }, [open, edition])


  const poll = (sessionID: string, current: number, deadline: number) => {
    let failures = 0
    setPolling(true)
    const tick = async () => {
      if (generation.current !== current) return
      timer.current = null
      if (Date.now() >= deadline) {
        setPolling(false)
        setExpired(true)
        return
      }
      const controller = new AbortController()
      request.current = controller
      // Bound each request and the overall session, even if the network hangs.
      const timeout = setTimeout(() => controller.abort(), Math.min(60000, deadline - Date.now()))
      let delay = 3000
      try {
        const resp = await api<{ pending?: boolean; account?: unknown }>('/admin/api/oauth/workbuddy/poll', {
          method: 'POST', signal: controller.signal,
          json: { session_id: sessionID, label: labelRef.current.trim() },
        })
        if (generation.current !== current) return
        failures = 0
        if (!resp?.pending) {
          if (!resp?.account) throw new ApiError(502, '授权响应缺少账号，正在重试')
          cancelPoll()
          setPolling(false)
          toast.success('账号已添加')
          onOpenChange(false)
          onDone()
          return
        }
      } catch (e) {
        if (generation.current !== current) return
        if (e instanceof ApiError && e.status === 410) {
          setPolling(false)
          setExpired(true)
          return
        }
        if (!(e instanceof ApiError) || (e.status !== 0 && e.status !== 408 && e.status !== 429 && e.status < 500)) {
          setPolling(false)
          toast.error((e as Error).message)
          return
        }
        failures += 1
        delay = Math.min(30000, 3000 * 2 ** Math.min(failures, 4))
      } finally {
        clearTimeout(timeout)
        if (request.current === controller) request.current = null
      }
      if (generation.current === current) timer.current = setTimeout(tick, Math.min(delay, Math.max(0, deadline - Date.now())))
    }
    timer.current = setTimeout(tick, Math.min(3000, Math.max(0, deadline - Date.now())))
  }

  const startAuth = async () => {
    cancelPoll()
    const current = generation.current
    const controller = new AbortController()
    request.current = controller
    setPolling(false)
    setExpired(false)
    setBusy(true)
    try {
      const resp = await api<OAuthStartResp>('/admin/api/oauth/workbuddy/authorize', { method: 'POST', signal: controller.signal, json: { site } })
      if (generation.current !== current) return
      setSession(resp)
      window.open(resp.auth_url, '_blank')
      poll(resp.session_id, current, Date.now() + resp.expires_in * 1000)
    } catch (e) {
      if (generation.current === current) toast.error((e as Error).message)
    } finally {
      if (request.current === controller) request.current = null
      if (generation.current === current) setBusy(false)
    }
  }

  const pasteSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (!pasteToken.trim()) return
    setBusy(true)
    try {
      await api('/admin/api/accounts', {
        method: 'POST',
        json: { engine: site, label: label.trim(), credentials: { token: pasteToken.trim(), site } },
      })
      toast.success('账号已添加')
      onOpenChange(false)
      onDone()
    } catch (err) {
      toast.error((err as Error).message)
    } finally {
      setBusy(false)
    }
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-[520px]">
        <form onSubmit={pasteSubmit} className="space-y-4">
          <DialogHeader>
            <DialogTitle className="text-[15px]">{site === 'workbuddy-ai' ? '添加 WorkBuddy AI 账号' : '添加 WorkBuddy 账号'}</DialogTitle>
            <DialogDescription className="text-[13px]">{site === 'workbuddy-ai' ? '国际服 www.workbuddy.ai。' : '国服 copilot.tencent.com。'}扫码授权或粘贴 accessToken，两个发行版的登录入口不能混用。</DialogDescription>
          </DialogHeader>
          <div className="rounded-md border bg-muted/40 px-3 py-2 text-[13px]">
            {site === 'workbuddy-ai' ? 'WorkBuddy AI · www.workbuddy.ai' : 'WorkBuddy · copilot.tencent.com'}
          </div>
          {!session ? (
            <Button type="button" onClick={startAuth} disabled={busy} className="w-full">
              {busy ? <Loader2 className="animate-spin" /> : null} 开始扫码授权
            </Button>
          ) : (
            <>
              <OAuthLinkBlock engine="workbuddy" url={session.auth_url} onExpired={busy ? undefined : startAuth} />
              <div className="flex items-center gap-2 text-[12px] text-muted-foreground">
                {polling && <Loader2 className="h-3.5 w-3.5 animate-spin" />} {polling ? '等待授权完成（网络异常时会自动重试）…' : expired ? '授权已过期，请重新生成链接' : '已停止轮询，可重新生成链接'}
              </div>
            </>
          )}
          <div className="space-y-2 border-t pt-3">
            <Field label="或直接粘贴 accessToken（按上方发行版入池）" htmlFor="wb-token">
              <Textarea id="wb-token" rows={2} spellCheck={false} value={pasteToken} onChange={(e) => setPasteToken(e.target.value)} className="font-mono text-[11px]" placeholder="Authorization: Bearer 后面的 JWT" />
            </Field>
            <Field label="名称（可选）" htmlFor="wb-label">
              <Input id="wb-label" value={label} onChange={(e) => setLabel(e.target.value)} placeholder="留空使用账号邮箱" />
            </Field>
          </div>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={() => onOpenChange(false)}>
              取消
            </Button>
            <Button type="submit" disabled={busy || !pasteToken.trim()}>
              添加
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}

/** Google Flow：粘贴 storage-state.json 的 cookies。 */
export function AddFlowDialog({ open, onOpenChange, onDone }: { open: boolean; onOpenChange: (o: boolean) => void; onDone: () => void }) {
  const [label, setLabel] = useState('')
  const [cookies, setCookies] = useState('')
  const [projectID, setProjectID] = useState('')
  const [proxy, setProxy] = useState('')
  const [busy, setBusy] = useState(false)
  useEffect(() => { if (open) { setLabel(''); setCookies(''); setProjectID(''); setProxy('') } }, [open])
  const submit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (!cookies.trim()) return
    setBusy(true)
    try {
      const credentials: Record<string, string> = { cookies: cookies.trim() }
      if (projectID.trim()) credentials.project_id = projectID.trim()
      if (proxy.trim()) credentials.proxy = proxy.trim()
      await api('/admin/api/accounts', { method: 'POST', json: { engine: 'flow', label: label.trim() || 'Google Flow', credentials } })
      toast.success('Flow 账号已添加')
      onOpenChange(false)
      onDone()
    } catch (err) {
      toast.error((err as Error).message)
    } finally {
      setBusy(false)
    }
  }
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-[560px]">
        <form onSubmit={submit} className="space-y-4">
          <DialogHeader>
            <DialogTitle className="text-[15px]">添加 Google Flow 账号</DialogTitle>
            <DialogDescription className="text-[13px]">粘贴 Playwright storage-state.json 的 cookies 数组或 Cookie 头；每次生成需本机 Chrome / Edge 打码。</DialogDescription>
          </DialogHeader>
          <Field label="名称" htmlFor="flow-label">
            <Input id="flow-label" value={label} onChange={(e) => setLabel(e.target.value)} placeholder="示例：Flow 主号" />
          </Field>
          <Field label="Cookie 登录态" htmlFor="flow-cookies">
            <Textarea id="flow-cookies" rows={8} required spellCheck={false} value={cookies} onChange={(e) => setCookies(e.target.value)} className="font-mono text-[11px]" placeholder='[{"name":"OSID","value":"...","domain":".google.com"}] 或 OSID=...; SID=...' />
          </Field>
          <div className="grid grid-cols-2 gap-3">
            <Field label="项目 ID（可选）" htmlFor="flow-project">
              <Input id="flow-project" value={projectID} onChange={(e) => setProjectID(e.target.value)} placeholder="留空自动创建" />
            </Field>
            <Field label="账号代理（可选）" htmlFor="flow-proxy">
              <Input id="flow-proxy" value={proxy} onChange={(e) => setProxy(e.target.value)} placeholder="http://127.0.0.1:7890" />
            </Field>
          </div>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={() => onOpenChange(false)}>取消</Button>
            <Button type="submit" disabled={busy || !cookies.trim()}>添加</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}

/** Flow：更新 Cookie 登录态。 */
export function FlowCredsDialog({ account, onOpenChange, onDone }: { account: { id: number; label: string; engine: string } | null; onOpenChange: (o: boolean) => void; onDone: () => void }) {
  const [cookies, setCookies] = useState('')
  const [projectID, setProjectID] = useState('')
  const [proxy, setProxy] = useState('')
  const [busy, setBusy] = useState(false)
  useEffect(() => { if (account) { setCookies(''); setProjectID(''); setProxy('') } }, [account])
  const submit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (!account || !cookies.trim()) return
    setBusy(true)
    try {
      const credentials: Record<string, string> = { cookies: cookies.trim() }
      if (projectID.trim()) credentials.project_id = projectID.trim()
      if (proxy.trim()) credentials.proxy = proxy.trim()
      await api(`/admin/api/accounts/${account.id}/credentials`, { method: 'PUT', json: { credentials } })
      toast.success('Flow 凭据已更新')
      onOpenChange(false)
      onDone()
    } catch (err) {
      toast.error((err as Error).message)
    } finally {
      setBusy(false)
    }
  }
  return (
    <Dialog open={!!account} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-[560px]">
        <form onSubmit={submit} className="space-y-4">
          <DialogHeader>
            <DialogTitle className="text-[15px]">更新 Flow 凭据</DialogTitle>
            <DialogDescription className="text-[13px]">{account?.label} · 旧 Cookie 会被替换。</DialogDescription>
          </DialogHeader>
          <Field label="Cookie 登录态" htmlFor="flow-creds">
            <Textarea id="flow-creds" rows={8} required spellCheck={false} value={cookies} onChange={(e) => setCookies(e.target.value)} className="font-mono text-[11px]" />
          </Field>
          <div className="grid grid-cols-2 gap-3">
            <Field label="项目 ID（可选）" htmlFor="flow-creds-project"><Input id="flow-creds-project" value={projectID} onChange={(e) => setProjectID(e.target.value)} /></Field>
            <Field label="账号代理（可选）" htmlFor="flow-creds-proxy"><Input id="flow-creds-proxy" value={proxy} onChange={(e) => setProxy(e.target.value)} /></Field>
          </div>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={() => onOpenChange(false)}>取消</Button>
            <Button type="submit" disabled={busy || !cookies.trim()}>保存</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}

/** 组装 Flow Music 凭据：Cookie .0/.1、Cookie 头 / 会话 JSON、或 refresh_token 三选一。 */
function flowMusicCredentials(f: { cookie0: string; cookie1: string; pasted: string; refreshToken: string; apikey: string; proxy: string }) {
  const credentials: Record<string, string> = {}
  const pasted = f.pasted.trim()
  if (f.cookie0.trim() || f.cookie1.trim()) {
    credentials.cookie_0 = f.cookie0.trim()
    credentials.cookie_1 = f.cookie1.trim()
  } else if (pasted) {
    // 会话 JSON（含 refresh_token）或 base64- 开头的 Cookie 值走 session，其余按 Cookie 头 / Cookie 数组解析。
    if ((pasted.startsWith('{') && pasted.includes('refresh_token') && !pasted.includes('"cookies"')) || pasted.startsWith('base64-')) credentials.session = pasted
    else credentials.cookies = pasted
  }
  if (f.refreshToken.trim()) credentials.refresh_token = f.refreshToken.trim()
  if (f.apikey.trim()) credentials.apikey = f.apikey.trim()
  if (f.proxy.trim()) credentials.proxy = f.proxy.trim()
  return credentials
}

function FlowMusicFields({ prefix, v, set }: { prefix: string; v: Record<string, string>; set: (k: string, val: string) => void }) {
  return (
    <>
      <div className="grid grid-cols-2 gap-3">
        <Field label="sb-sb-auth-token.0" htmlFor={`${prefix}-c0`}>
          <Input id={`${prefix}-c0`} spellCheck={false} value={v.cookie0} onChange={(e) => set('cookie0', e.target.value)} className="font-mono text-[11px]" placeholder="base64-..." />
        </Field>
        <Field label="sb-sb-auth-token.1" htmlFor={`${prefix}-c1`}>
          <Input id={`${prefix}-c1`} spellCheck={false} value={v.cookie1} onChange={(e) => set('cookie1', e.target.value)} className="font-mono text-[11px]" />
        </Field>
      </div>
      <Field label="或粘贴 Cookie 头 / 会话 JSON" htmlFor={`${prefix}-pasted`}>
        <Textarea id={`${prefix}-pasted`} rows={4} spellCheck={false} value={v.pasted} onChange={(e) => set('pasted', e.target.value)} className="font-mono text-[11px]" placeholder='sb-sb-auth-token.0=...; sb-sb-auth-token.1=... 或 {"access_token":"...","refresh_token":"..."}' />
      </Field>
      <div className="grid grid-cols-2 gap-3">
        <Field label="或 refresh_token" htmlFor={`${prefix}-rt`}>
          <Input id={`${prefix}-rt`} spellCheck={false} value={v.refreshToken} onChange={(e) => set('refreshToken', e.target.value)} className="font-mono text-[11px]" />
        </Field>
        <Field label="apikey（anon key，可选）" htmlFor={`${prefix}-ak`}>
          <Input id={`${prefix}-ak`} spellCheck={false} value={v.apikey} onChange={(e) => set('apikey', e.target.value)} className="font-mono text-[11px]" placeholder="留空用配置 engines.flowmusic.anon_key" />
        </Field>
      </div>
      <Field label="账号代理（可选）" htmlFor={`${prefix}-proxy`}>
        <Input id={`${prefix}-proxy`} value={v.proxy} onChange={(e) => set('proxy', e.target.value)} placeholder="http://127.0.0.1:7890" />
      </Field>
    </>
  )
}

const emptyFlowMusic = { cookie0: '', cookie1: '', pasted: '', refreshToken: '', apikey: '', proxy: '' }
const flowMusicFilled = (v: typeof emptyFlowMusic) => !!(v.cookie0.trim() || v.cookie1.trim() || v.pasted.trim() || v.refreshToken.trim())

/** Google Flow Music：导入 Supabase 会话（refresh_token 会轮换，导入后不要在浏览器里退出登录）。 */
export function AddFlowMusicDialog({ open, onOpenChange, onDone }: { open: boolean; onOpenChange: (o: boolean) => void; onDone: () => void }) {
  const [label, setLabel] = useState('')
  const [v, setV] = useState(emptyFlowMusic)
  const [busy, setBusy] = useState(false)
  useEffect(() => { if (open) { setLabel(''); setV(emptyFlowMusic) } }, [open])
  const submit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (!flowMusicFilled(v)) return
    setBusy(true)
    try {
      await api('/admin/api/accounts', { method: 'POST', json: { engine: 'flowmusic', label: label.trim(), credentials: flowMusicCredentials(v) } })
      toast.success('Flow Music 账号已添加')
      onOpenChange(false)
      onDone()
    } catch (err) {
      toast.error((err as Error).message)
    } finally {
      setBusy(false)
    }
  }
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-[560px]">
        <form onSubmit={submit} className="space-y-4">
          <DialogHeader>
            <DialogTitle className="text-[15px]">添加 Google Flow Music 账号</DialogTitle>
            <DialogDescription className="text-[13px]">在 www.flowmusic.app 登录后，从开发者工具 → 应用 → Cookie 复制 sb-sb-auth-token.0 / .1。refresh_token 会轮换：导入后请勿在该浏览器里退出登录。</DialogDescription>
          </DialogHeader>
          <Field label="名称" htmlFor="fm-label">
            <Input id="fm-label" value={label} onChange={(e) => setLabel(e.target.value)} placeholder="示例：Flow Music 主号" />
          </Field>
          <FlowMusicFields prefix="fm" v={v} set={(k, val) => setV((p) => ({ ...p, [k]: val }))} />
          <DialogFooter>
            <Button type="button" variant="outline" onClick={() => onOpenChange(false)}>取消</Button>
            <Button type="submit" disabled={busy || !flowMusicFilled(v)}>添加</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}

/** Flow Music：重新导入会话（apikey / 代理留空沿用旧值）。 */
export function FlowMusicCredsDialog({ account, onOpenChange, onDone }: { account: { id: number; label: string; engine: string } | null; onOpenChange: (o: boolean) => void; onDone: () => void }) {
  const [v, setV] = useState(emptyFlowMusic)
  const [busy, setBusy] = useState(false)
  useEffect(() => { if (account) setV(emptyFlowMusic) }, [account])
  const submit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (!account || !flowMusicFilled(v)) return
    setBusy(true)
    try {
      await api(`/admin/api/accounts/${account.id}/credentials`, { method: 'PUT', json: { credentials: flowMusicCredentials(v) } })
      toast.success('Flow Music 凭据已更新')
      onOpenChange(false)
      onDone()
    } catch (err) {
      toast.error((err as Error).message)
    } finally {
      setBusy(false)
    }
  }
  return (
    <Dialog open={!!account} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-[560px]">
        <form onSubmit={submit} className="space-y-4">
          <DialogHeader>
            <DialogTitle className="text-[15px]">更新 Flow Music 凭据</DialogTitle>
            <DialogDescription className="text-[13px]">{account?.label} · 旧会话会被替换。</DialogDescription>
          </DialogHeader>
          <FlowMusicFields prefix="fm-creds" v={v} set={(k, val) => setV((p) => ({ ...p, [k]: val }))} />
          <DialogFooter>
            <Button type="button" variant="outline" onClick={() => onOpenChange(false)}>取消</Button>
            <Button type="submit" disabled={busy || !flowMusicFilled(v)}>保存</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}

/** TeleAgent：浏览器登录授权 + 粘贴 token。 */
export function AddTeleAgentDialog({ open, onOpenChange, onDone }: { open: boolean; onOpenChange: (o: boolean) => void; onDone: () => void }) {
  const [mode, setMode] = useState<'oauth' | 'paste'>('oauth')
  const [session, setSession] = useState<OAuthStartResp | null>(null)
  const [callback, setCallback] = useState('')
  const [pasteToken, setPasteToken] = useState('')
  const [label, setLabel] = useState('')
  const [busy, setBusy] = useState(false)

  useEffect(() => {
    if (!open) {
      setSession(null)
      setCallback('')
      setPasteToken('')
      setLabel('')
      setMode('oauth')
    }
  }, [open])

  const startAuthorize = async () => {
    setBusy(true)
    try {
      const resp = await api<OAuthStartResp>('/admin/api/oauth/teleagent/authorize', { method: 'POST', json: {} })
      setSession(resp)
      window.open(resp.auth_url, '_blank')
    } catch (e) {
      toast.error((e as Error).message)
    } finally {
      setBusy(false)
    }
  }

  const exchange = async (e: React.FormEvent) => {
    e.preventDefault()
    if (!session || !callback.trim()) return
    setBusy(true)
    try {
      await api('/admin/api/oauth/teleagent/exchange', { method: 'POST', json: { session_id: session.session_id, code: callback.trim(), label: label.trim() } })
      toast.success('账号已添加，正在初始化')
      onOpenChange(false)
      onDone()
    } catch (err) {
      toast.error((err as Error).message)
    } finally {
      setBusy(false)
    }
  }

  const pasteSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (!pasteToken.trim()) return
    setBusy(true)
    try {
      await api('/admin/api/accounts', { method: 'POST', json: { engine: 'teleagent', label: label.trim(), credentials: { token: pasteToken.trim() } } })
      toast.success('账号已添加，正在初始化')
      onOpenChange(false)
      onDone()
    } catch (err) {
      toast.error((err as Error).message)
    } finally {
      setBusy(false)
    }
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-[520px]">
        <div className="mb-2 flex gap-1 rounded-md bg-muted p-1 text-[12px]">
          <button type="button" className={`flex-1 rounded px-2 py-1 ${mode === 'oauth' ? 'bg-background shadow-sm font-medium' : 'text-muted-foreground'}`} onClick={() => setMode('oauth')}>
            浏览器登录（推荐）
          </button>
          <button type="button" className={`flex-1 rounded px-2 py-1 ${mode === 'paste' ? 'bg-background shadow-sm font-medium' : 'text-muted-foreground'}`} onClick={() => setMode('paste')}>
            粘贴 token
          </button>
        </div>
        {mode === 'oauth' ? (
          <form onSubmit={exchange} className="space-y-4">
            <DialogHeader>
              <DialogTitle className="text-[15px]">添加 TeleAgent 账号</DialogTitle>
              <DialogDescription className="text-[13px]">打开登录页登录天翼 AI 账号，完成后从 Cookie 复制 x-token 粘贴回来即可。</DialogDescription>
            </DialogHeader>
            {!session ? (
              <Button type="button" onClick={startAuthorize} disabled={busy} className="w-full">
                {busy ? <Loader2 className="animate-spin" /> : null} 生成登录链接
              </Button>
            ) : (
              <>
                <OAuthLinkBlock engine="teleagent" url={session.auth_url} onExpired={startAuthorize} />
                <Field label="第 2 步：粘贴 x-token Cookie 值" htmlFor="ta-callback">
                  <Textarea
                    id="ta-callback"
                    rows={3}
                    required
                    autoFocus
                    spellCheck={false}
                    value={callback}
                    onChange={(e) => setCallback(e.target.value)}
                    className="font-mono text-[11px]"
                    placeholder="开发者工具 → 应用 → Cookie → agent.teleai.com.cn → x-token 的值"
                  />
                </Field>
                <Field label="名称（可选）" htmlFor="ta-label">
                  <Input id="ta-label" value={label} onChange={(e) => setLabel(e.target.value)} placeholder="留空使用账号手机号" />
                </Field>
              </>
            )}
            <DialogFooter>
              <Button type="button" variant="outline" onClick={() => onOpenChange(false)}>
                取消
              </Button>
              <Button type="submit" disabled={busy || !session || !callback.trim()}>
                完成授权
              </Button>
            </DialogFooter>
          </form>
        ) : (
          <form onSubmit={pasteSubmit} className="space-y-4">
            <DialogHeader>
              <DialogTitle className="text-[15px]">添加 TeleAgent 账号</DialogTitle>
              <DialogDescription className="text-[13px]">粘贴登录后的 token（即 X-Token，形如 tenant:JWT）；也可在本机用 scripts/import-teleagent-accounts.go 导入桌面端登录态。</DialogDescription>
            </DialogHeader>
            <Field label="token（X-Token）" htmlFor="ta-token">
              <Textarea id="ta-token" rows={3} required autoFocus spellCheck={false} value={pasteToken} onChange={(e) => setPasteToken(e.target.value)} className="font-mono text-[11px]" />
            </Field>
            <Field label="名称（可选）" htmlFor="ta-token-label">
              <Input id="ta-token-label" value={label} onChange={(e) => setLabel(e.target.value)} placeholder="留空使用账号手机号" />
            </Field>
            <DialogFooter>
              <Button type="button" variant="outline" onClick={() => onOpenChange(false)}>
                取消
              </Button>
              <Button type="submit" disabled={busy}>
                添加
              </Button>
            </DialogFooter>
          </form>
        )}
      </DialogContent>
    </Dialog>
  )
}

/** Cursor：只有粘贴。access token 与用户 API key 都收，不校验格式。 */
export function AddCursorDialog({ open, onOpenChange, onDone }: { open: boolean; onOpenChange: (o: boolean) => void; onDone: () => void }) {
  const [secret, setSecret] = useState('')
  const [label, setLabel] = useState('')
  const [busy, setBusy] = useState(false)

  useEffect(() => {
    if (!open) {
      setSecret('')
      setLabel('')
    }
  }, [open])

  const submit = async (e: React.FormEvent) => {
    e.preventDefault()
    const value = secret.trim()
    if (!value) return
    setBusy(true)
    try {
      // 三段式 JWT 当 access token，其余一律当 API key，由引擎首次使用时兑换。
      const credentials = value.split('.').length === 3 ? { token: value } : { api_key: value }
      await api('/admin/api/accounts', { method: 'POST', json: { engine: 'cursor', label: label.trim(), credentials } })
      toast.success('账号已添加，正在初始化')
      onOpenChange(false)
      onDone()
    } catch (err) {
      toast.error((err as Error).message)
    } finally {
      setBusy(false)
    }
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-[520px]">
        <form onSubmit={submit} className="space-y-4">
          <DialogHeader>
            <DialogTitle className="text-[15px]">添加 Cursor 账号</DialogTitle>
            <DialogDescription className="text-[13px]">粘贴 access token，或 Cursor 的用户 API key。API key 会在首次使用时兑换成 token，只留在内存里。</DialogDescription>
          </DialogHeader>
          <Field label="access token 或 API key" htmlFor="cursor-secret">
            <Textarea id="cursor-secret" rows={3} required autoFocus spellCheck={false} value={secret} onChange={(e) => setSecret(e.target.value)} className="font-mono text-[11px]" />
          </Field>
          <Field label="名称（可选）" htmlFor="cursor-label">
            <Input id="cursor-label" value={label} onChange={(e) => setLabel(e.target.value)} placeholder="留空自动生成" />
          </Field>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={() => onOpenChange(false)}>
              取消
            </Button>
            <Button type="submit" disabled={busy || !secret.trim()}>
              添加
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}

/** 订阅引擎更新凭据弹窗（refresh_token / token）。 */
export function SubCredsDialog({
  account,
  onOpenChange,
  onDone,
}: {
  account: { id: number; label: string; engine: string } | null
  onOpenChange: (o: boolean) => void
  onDone: () => void
}) {
  const isTokenEngine = account?.engine === 'workbuddy' || account?.engine === 'workbuddy-ai' || account?.engine === 'teleagent' || account?.engine === 'cursor'
  const [value, setValue] = useState('')
  const [busy, setBusy] = useState(false)
  useEffect(() => {
    if (account) setValue('')
  }, [account])
  const submit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (!account || !value.trim()) return
    setBusy(true)
    try {
      const trimmed = value.trim()
      // Cursor 同一栏既收 access token 也收 API key：三段式 JWT 当 token，其余当 api_key。
      const credentials =
        account.engine === 'cursor' ? (trimmed.split('.').length === 3 ? { token: trimmed } : { api_key: trimmed }) : isTokenEngine ? { token: trimmed } : { refresh_token: trimmed }
      await api(`/admin/api/accounts/${account.id}/credentials`, { method: 'PUT', json: { credentials } })
      toast.success('凭据已更新，账号重新初始化中')
      onOpenChange(false)
      onDone()
    } catch (err) {
      toast.error((err as Error).message)
    } finally {
      setBusy(false)
    }
  }
  return (
    <Dialog open={!!account} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-[480px]">
        <form onSubmit={submit} className="space-y-4">
          <DialogHeader>
            <DialogTitle className="text-[15px]">更新凭据</DialogTitle>
            <DialogDescription className="text-[13px]">{account?.label} · 旧凭据会被替换，账号将重新初始化。</DialogDescription>
          </DialogHeader>
          <Field label={account?.engine === 'teleagent' ? 'token（X-Token）' : account?.engine === 'cursor' ? 'access token 或 API key' : isTokenEngine ? 'accessToken' : 'refresh_token'} htmlFor="sub-cred">
            <Textarea id="sub-cred" rows={3} required autoFocus spellCheck={false} value={value} onChange={(e) => setValue(e.target.value)} className="font-mono text-[11px]" />
          </Field>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={() => onOpenChange(false)}>
              取消
            </Button>
            <Button type="submit" disabled={busy}>
              保存
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}

/** 第三方 Key：base_url + api_key。 */
export function AddCustomKeyDialog({
  open,
  onOpenChange,
  onDone,
}: {
  open: boolean
  onOpenChange: (o: boolean) => void
  onDone: () => void
}) {
  const [label, setLabel] = useState('')
  const [baseURL, setBaseURL] = useState('')
  const [apiKey, setAPIKey] = useState('')
  const [models, setModels] = useState('')
  const [proxy, setProxy] = useState('')
  const [fetched, setFetched] = useState<string[]>([])
  const [busy, setBusy] = useState(false)
  const [probing, setProbing] = useState(false)

  useEffect(() => {
    if (!open) {
      setLabel('')
      setBaseURL('')
      setAPIKey('')
      setModels('')
      setProxy('')
      setFetched([])
    }
  }, [open])

  const parseModels = () =>
    models
      .split(/[\n,]/)
      .map((s) => s.trim())
      .filter(Boolean)

  const probe = async () => {
    if (!baseURL.trim() || !apiKey.trim()) return
    setProbing(true)
    try {
      const resp = await api<{ models: string[] }>('/admin/api/custom/models', {
        method: 'POST',
        json: { base_url: baseURL.trim(), api_key: apiKey.trim(), proxy: proxy.trim() || undefined },
      })
      setFetched(resp.models || [])
      if ((resp.models || []).length) {
        setModels((resp.models || []).join('\n'))
        toast.success(`已获取 ${resp.models.length} 个模型`)
      } else {
        toast.message('上游未返回模型，可手动填写模型 ID')
      }
    } catch (e) {
      toast.error((e as Error).message)
    } finally {
      setProbing(false)
    }
  }

  const submit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (!baseURL.trim() || !apiKey.trim()) return
    setBusy(true)
    try {
      await api('/admin/api/accounts', {
        method: 'POST',
        json: {
          engine: 'custom',
          label: label.trim() || undefined,
          credentials: {
            base_url: baseURL.trim(),
            api_key: apiKey.trim(),
            models: parseModels(),
            proxy: proxy.trim() || undefined,
          },
        },
      })
      toast.success('第三方 Key 已添加')
      onOpenChange(false)
      onDone()
    } catch (err) {
      toast.error((err as Error).message)
    } finally {
      setBusy(false)
    }
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-[520px]">
        <form onSubmit={submit} className="space-y-4">
          <DialogHeader>
            <DialogTitle className="text-[15px]">添加第三方 Key</DialogTitle>
            <DialogDescription className="text-[13px]">
              填供应商 Base URL 和 API Key。协议为 OpenAI 兼容（/v1/chat/completions）。地址可带或不带 /v1。
            </DialogDescription>
          </DialogHeader>
          <Field label="名称" htmlFor="custom-label">
            <Input id="custom-label" value={label} onChange={(e) => setLabel(e.target.value)} placeholder="例如 OpenRouter / 硅基流动" />
          </Field>
          <Field label="请求地址（Base URL）" htmlFor="custom-url">
            <Input
              id="custom-url"
              required
              spellCheck={false}
              value={baseURL}
              onChange={(e) => setBaseURL(e.target.value)}
              placeholder="https://api.example.com 或 …/v1"
              className="font-mono text-[12px]"
            />
          </Field>
          <Field label="API Key" htmlFor="custom-key">
            <Input
              id="custom-key"
              required
              type="password"
              autoComplete="off"
              spellCheck={false}
              value={apiKey}
              onChange={(e) => setAPIKey(e.target.value)}
              placeholder="sk-…"
              className="font-mono text-[12px]"
            />
          </Field>
          <div className="space-y-2">
            <div className="flex items-center justify-between gap-2">
              <label className="text-[12px] font-medium" htmlFor="custom-models">
                模型列表（可选）
              </label>
              <Button type="button" variant="outline" size="sm" disabled={probing || !baseURL.trim() || !apiKey.trim()} onClick={probe}>
                {probing ? <Loader2 className="animate-spin" /> : null} 获取模型列表
              </Button>
            </div>
            <Textarea
              id="custom-models"
              rows={4}
              spellCheck={false}
              value={models}
              onChange={(e) => setModels(e.target.value)}
              placeholder={'每行一个模型 ID，或逗号分隔\n例如：gpt-4o\nclaude-sonnet-4'}
              className="font-mono text-[11px]"
            />
            {fetched.length > 0 && <p className="text-[11px] text-muted-foreground">已探测到 {fetched.length} 个模型，可编辑后保存</p>}
          </div>
          <Field label="代理（可选）" htmlFor="custom-proxy">
            <Input id="custom-proxy" spellCheck={false} value={proxy} onChange={(e) => setProxy(e.target.value)} placeholder="http://127.0.0.1:7890" className="font-mono text-[12px]" />
          </Field>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={() => onOpenChange(false)}>
              取消
            </Button>
            <Button type="submit" disabled={busy || !baseURL.trim() || !apiKey.trim()}>
              {busy ? <Loader2 className="animate-spin" /> : null} 添加
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}

/** 更新第三方 Key 凭据。 */
export function CustomCredsDialog({
  account,
  onOpenChange,
  onDone,
}: {
  account: { id: number; label: string; engine: string } | null
  onOpenChange: (o: boolean) => void
  onDone: () => void
}) {
  const [baseURL, setBaseURL] = useState('')
  const [apiKey, setAPIKey] = useState('')
  const [models, setModels] = useState('')
  const [busy, setBusy] = useState(false)
  useEffect(() => {
    if (account) {
      setBaseURL('')
      setAPIKey('')
      setModels('')
    }
  }, [account])
  const submit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (!account || !baseURL.trim() || !apiKey.trim()) return
    setBusy(true)
    try {
      await api(`/admin/api/accounts/${account.id}/credentials`, {
        method: 'PUT',
        json: {
          credentials: {
            base_url: baseURL.trim(),
            api_key: apiKey.trim(),
            models: models
              .split(/[\n,]/)
              .map((s) => s.trim())
              .filter(Boolean),
          },
        },
      })
      toast.success('凭据已更新')
      onOpenChange(false)
      onDone()
    } catch (err) {
      toast.error((err as Error).message)
    } finally {
      setBusy(false)
    }
  }
  return (
    <Dialog open={!!account} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-[480px]">
        <form onSubmit={submit} className="space-y-4">
          <DialogHeader>
            <DialogTitle className="text-[15px]">更新第三方 Key</DialogTitle>
            <DialogDescription className="text-[13px]">{account?.label} · 替换 Base URL 与 API Key。</DialogDescription>
          </DialogHeader>
          <Field label="请求地址" htmlFor="custom-cred-url">
            <Input id="custom-cred-url" required spellCheck={false} value={baseURL} onChange={(e) => setBaseURL(e.target.value)} className="font-mono text-[12px]" />
          </Field>
          <Field label="API Key" htmlFor="custom-cred-key">
            <Input id="custom-cred-key" required type="password" autoComplete="off" spellCheck={false} value={apiKey} onChange={(e) => setAPIKey(e.target.value)} className="font-mono text-[12px]" />
          </Field>
          <Field label="模型列表（可选）" htmlFor="custom-cred-models">
            <Textarea id="custom-cred-models" rows={3} spellCheck={false} value={models} onChange={(e) => setModels(e.target.value)} className="font-mono text-[11px]" />
          </Field>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={() => onOpenChange(false)}>
              取消
            </Button>
            <Button type="submit" disabled={busy}>
              保存
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}
