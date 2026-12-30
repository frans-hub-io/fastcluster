import type { components } from './schema.gen';

type S = components['schemas'];

/** The contract declares `detail` as an object without properties, so the generated type allows none. */
export type AuditRecord = Omit<S['AuditRecord'], 'detail'> & { detail: Record<string, unknown> };
export type AuditList = Omit<S['AuditList'], 'items'> & { items: AuditRecord[] };
export type Budget = S['Budget'];
export type Cluster = S['Cluster'];
export type ClusterList = S['ClusterList'];
export type ClusterUsage = S['ClusterUsage'];
export type Condition = S['Condition'];
export type CreateCluster = S['CreateCluster'];
export type CreatedToken = S['CreatedToken'];
export type CreateToken = S['CreateToken'];
export type ErrorCode = S['ErrorCode'];
export type EventList = S['EventList'];
export type Info = S['Info'];
export type Kubeconfig = S['Kubeconfig'];
export type KubeconfigKind = S['KubeconfigKind'];
export type LimitedResource = S['LimitedResource'];
export type Me = S['Me'];
export type Profile = S['Profile'];
export type ProfileList = S['ProfileList'];
export type Quota = S['Quota'];
export type Member = S['Member'];
export type Resources = S['Resources'];
export type RevokedTokens = S['RevokedTokens'];
export type SubjectUsage = S['SubjectUsage'];
export type Team = S['Team'];
export type TeamList = S['TeamList'];
export type Token = S['Token'];
export type TokenList = S['TokenList'];
export type Totals = S['Totals'];
export type UsageReport = S['UsageReport'];
