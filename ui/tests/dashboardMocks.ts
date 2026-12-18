/** Minimal GET responses the dashboard shell needs, with every optional runtime turned off. */
export function idleDashboard(identity: string): Record<string, unknown> {
  return {
    '/api/environments': [{
      id: 'local', name: 'This machine', backend: 'local', address: 'loopback', identity,
      capabilities: [], labels: {}, state: 'online', revision: 1, revoked: false, remoteRevoked: false, owned: true,
    }],
    '/api/settings': { dockerEnabled: false, kubernetesEnabled: false, vmsEnabled: false, theme: 'dark', protectedBranches: [] },
    '/api/docker/status': { available: false, enabled: false, context: identity },
    '/api/docker/cleanup': { enabled: false, dockerEnabled: false, runs: [] },
    '/api/docker/containers/snapshot': { instanceId: identity, revision: 1, available: false, stale: false, containers: [], capabilities: {} },
    '/api/kubernetes/status': { available: false, enabled: false },
    '/api/integrations/tailscale': { installed: false, ready: false, message: 'Not installed', exposures: [] },
  }
}
