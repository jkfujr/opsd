import { useQueries } from '@tanstack/react-query';
import { get } from '../api/http';
import type { NodeList, Operation } from '../api/types';
import { useVisible } from '../lib/hooks';
import { useNodes } from './queries';
import { useSession } from './session';

export function useTargetPermissions(ids: readonly (string | undefined)[]) {
  const { local_node_id: local } = useSession();
  const visible = useVisible();
  const { data } = useNodes();
  const nodes = new Map(data?.items.map((node) => [node.id, node]));
  const targets = [...new Set(ids.filter((id): id is string => {
    if (!id || id === local) return false;
    const node = nodes.get(id);
    return !!node?.connected && !node.revoked_at;
  }))];
  const results = useQueries({
    queries: targets.map((id) => ({
      queryKey: ['node-source-capabilities', id],
      queryFn: async ({ signal }: { signal: AbortSignal }) => {
        const list = await get<NodeList>('/nodes', { signal, query: { source_capabilities: id } });
        return list.items.find((node) => node.id === id)?.source_capabilities ?? null;
      },
      staleTime: 10_000,
      refetchInterval: visible ? 15_000 : false,
      retry: false,
    })),
  });
  const permissions = new Map(targets.map((id, index) => [id, results[index]]));
  return (id: string | undefined, capability: string): string | undefined => {
    if (!id) return '请选择目标节点';
    if (id === local) return;
    const target = nodes.get(id);
    if (target?.revoked_at) return '目标节点已撤销';
    if (target && !target.connected) return '目标节点离线';
    const query = permissions.get(id);
    if (!query || query.isError || !query.data) return '目标权限暂不可用';
    if (!query.data.includes(capability)) return '目标未授权';
  };
}

export function useTargetPermission(id: string | undefined, capability: string) {
  return useTargetPermissions([id])(id, capability);
}

const operationCapabilities: Record<string, string> = {
  container: 'manage_container', compose: 'manage_compose', compose_register: 'manage_compose', task_save: 'run_task', task_run: 'run_task',
  monitoring_config: 'manage_monitoring', monitoring_deploy: 'manage_monitoring',
  storage_root: 'manage_storage_root', storage_pool_create: 'write_storage', storage_pool_ec: 'write_storage',
  firewall: 'manage_firewall', firewall_config: 'manage_firewall', component: 'manage_firewall',
  database: 'manage_database', database_step: 'manage_database', shared_initialize: 'coordinate_shared',
  name: 'manage_identity', config: 'manage_identity', account: 'manage_identity',
};

export function useOperationPermission(operation?: Operation) {
  const capability = operation && operationCapabilities[operation.subject];
  const id = operation && (operation.coordinator_epoch ? operation.coordinator : operation.id.split('_', 1)[0]);
  const reason = useTargetPermission(capability ? id : undefined, capability ?? '');
  if (capability) return reason;
}
