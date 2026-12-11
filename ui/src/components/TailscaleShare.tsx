import { useState } from 'react'
import { apiGet, apiSend, errorMessage } from '../api'
import { usePolledResource } from '../hooks'
import { useMessages } from '../useMessages'
import type { Project, TailscaleExposure, TailscaleStatus } from '../types'

const FUNNEL_WARNING = 'Tailscale Funnel publishes this service on the public internet. Anyone with the URL can reach it, so make sure it has its own authentication. Continue?'

export function TailscaleShare({ project }: { project: Project }) {
  const { notifyError, notifyNotice } = useMessages()
  const [funnel, setFunnel] = useState(false)
  const [busy, setBusy] = useState(false)
  const { data, reload } = usePolledResource<TailscaleStatus | null>(
    (signal) => apiGet('/api/integrations/tailscale', signal),
    10000,
    [],
    'integrations:tailscale',
  )
  const exposures: TailscaleExposure[] = (data?.exposures ?? []).filter((exposure) => project.port > 0 && exposure.targetPort === project.port)
  const headingID = `tailscale-${project.id}`

  async function expose() {
    if (funnel && !window.confirm(FUNNEL_WARNING)) return
    setBusy(true)
    try {
      const exposure = await apiSend<TailscaleExposure>('/api/integrations/tailscale/expose', 'POST', { project: project.name, funnel })
      notifyNotice('localhost-ing', `${project.name} is ${exposure.funnel ? 'public' : 'on your tailnet'} at ${exposure.url}`)
      reload()
    } catch (err) {
      notifyError('localhost-ing', errorMessage(err, 'Unable to expose through Tailscale'))
    } finally {
      setBusy(false)
    }
  }

  async function unexpose(exposure: TailscaleExposure) {
    setBusy(true)
    try {
      await apiSend('/api/integrations/tailscale/unexpose', 'POST', { httpsPort: exposure.httpsPort })
      notifyNotice('localhost-ing', `Stopped sharing ${project.name} at ${exposure.url}`)
      reload()
    } catch (err) {
      notifyError('localhost-ing', errorMessage(err, 'Unable to stop Tailscale sharing'))
    } finally {
      setBusy(false)
    }
  }

  return (
    <section className="drawerPanel tailscaleShare" aria-labelledby={headingID}>
      <h3 id={headingID}>Tailscale sharing</h3>
      {!data ? <p>Checking Tailscale…</p>
        : !data.ready ? <p>{data.message || 'Tailscale is not ready.'}</p>
          : (
            <>
              {exposures.length === 0 ? <p>{project.port > 0 ? `Not shared. Sharing proxies local port ${project.port} under https://${data.dnsName}.` : 'Start the project to share it.'}</p> : (
                <ul className="tailscaleExposures">
                  {exposures.map((exposure) => (
                    <li key={`${exposure.httpsPort}${exposure.path}`}>
                      <a href={exposure.url} target="_blank" rel="noreferrer">{exposure.url}</a>
                      <small>{exposure.funnel ? ' public (Funnel)' : ' tailnet only'}</small>
                      <button type="button" disabled={busy} onClick={() => unexpose(exposure)}>Stop sharing</button>
                    </li>
                  ))}
                </ul>
              )}
              <div className="tailscaleControls">
                <label>
                  <input type="checkbox" checked={funnel} disabled={busy} onChange={(event) => setFunnel(event.target.checked)} />
                  {' '}Public internet (Funnel)
                </label>
                <button type="button" disabled={busy || project.port <= 0} onClick={expose}>
                  {exposures.length > 0 ? 'Update sharing' : 'Share on tailnet'}
                </button>
              </div>
            </>
          )}
    </section>
  )
}
