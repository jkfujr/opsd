import { createContext, useContext, useMemo, type ReactNode } from 'react';
import type { Operation } from '../api/types';
import { useNodes } from './queries';
import { useSession } from './session';

type TargetPermission = (id: string | undefined, capability: string) => string | undefined;
const TargetPermissions = createContext<TargetPermission>(() => '目标权限暂不可用');

export function TargetPermissionsProvider({ children }: { children: ReactNode }) {
  const { local_node_id: local } = useSession();
  const { data } = useNodes();
  const permission = useMemo<TargetPermission>(() => {
    const nodes = new Map(data?.items.map((node) => [node.id, node]));
    return (id, capability) => {
      if (!id) return '请选择目标节点';
      if (id === local) return;
      const target = nodes.get(id);
      if (target?.revoked_at) return '目标节点已撤销';
      if (target && !target.connected) return '目标节点离线';
      if (!target?.source_capabilities) return '目标权限暂不可用';
      if (!target.source_capabilities.includes(capability)) return '目标未授权';
    };
  }, [data, local]);
  return <TargetPermissions.Provider value={permission}>{children}</TargetPermissions.Provider>;
}

export const useTargetPermissions = () => useContext(TargetPermissions);

const operationCapabilities: Record<string, string> = {
  container: 'manage_container', compose: 'manage_compose', compose_register: 'manage_compose', task_save: 'run_task', task_run: 'run_task',
  monitoring_config: 'manage_monitoring', monitoring_deploy: 'manage_monitoring',
  storage_root: 'manage_storage_root', storage_pool_create: 'write_storage', storage_pool_ec: 'write_storage',
  firewall: 'manage_firewall', firewall_config: 'manage_firewall', component: 'manage_firewall',
  database: 'manage_database', database_step: 'manage_database', shared_initialize: 'coordinate_shared',
  name: 'manage_identity', config: 'manage_identity', account: 'manage_identity',
};

export function useOperationPermission(operation?: Operation) {
  const permission = useTargetPermissions();
  if (!operation) return;
  const capability = operationCapabilities[operation.subject];
  if (capability) return permission(operation.coordinator_epoch ? operation.coordinator : operation.id.split('_', 1)[0], capability);
}
