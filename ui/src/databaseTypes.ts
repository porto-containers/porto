import type { IntegrationStatus } from './types'

export type PostgresOperator = {
  installed: boolean
  ready: boolean
  managedBy?: 'porto' | 'external'
  version?: string
  availableVersion: string
  namespace?: string
  message: string
}

export type PostgresCluster = {
  name: string
  namespace: string
  state: 'starting' | 'ready' | 'degraded' | 'stopping' | 'stopped' | 'deleting'
  phase: string
  instances: number
  readyInstances: number
  primary?: string
  image?: string
  storage?: string
  managed: boolean
  createdAt: string
}

export type PostgresInventory = {
  context: string
  operator: PostgresOperator
  clusters: PostgresCluster[]
}

export type PostgresConnection = {
  host: string
  readOnlyHost: string
  service: string
  port: number
  database: string
  username: string
  password?: string
  secret: string
}

export type SQLiteDatabase = {
  id: string
  name: string
  kind: 'managed' | 'discovered'
  path: string
  sizeBytes: number
  tables?: number
  available: boolean
  project?: string
}

export type SQLiteInventory = {
  status: IntegrationStatus
  databases: SQLiteDatabase[]
}

export type SQLiteTable = {
  name: string
  rowCount: number
  columns: Array<{ name: string; type: string; nullable: boolean; primaryKey: boolean }>
}
