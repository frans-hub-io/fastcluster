import pipeline from '../snippets/pipeline.sh?raw';

export type System = 'unix' | 'windows';

export function systemOf(agent: string): System {
  return /windows/i.test(agent) ? 'windows' : 'unix';
}

/** A test of the console runs this file with the real program. */
export function pipelineSnippet(origin: string, cluster: string): string {
  return pipeline.replaceAll('__CONSOLE__', origin).replaceAll('__CLUSTER__', cluster).trimEnd();
}

export const loginCommand = (origin: string) => `fastcluster login --console ${origin}`;
export const kubeconfigCommand = (cluster: string) => `fastcluster kubeconfig ${cluster}`;

/** The same program and the same kubectl everywhere; only the variable for a downloaded file differs. */
export function fileCommands(system: System, file: string): string {
  const use = system === 'windows' ? `$env:KUBECONFIG = "$HOME\\Downloads\\${file}"` : `export KUBECONFIG=~/Downloads/${file}`;
  return `${use}\nkubectl get pods --all-namespaces`;
}
