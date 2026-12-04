// The service layer: this module's own routes and the host's grants, both
// reached through the client the host handed over, as the person signed in.
//
// The module's process cannot write a grant. What a person may do on a
// printer is written here, by the administrator's own session, through the
// host's grants API.
import type { ModuleHost } from '@prusa/connect-ui/slots';
import { bind, type components } from 'access-groups-client';

type Schemas = components['schemas'];

export type Status = Schemas['Status'];
export type Person = Schemas['Person'];
export type Group = Schemas['Group'];

/** The roles an administrator hands out here, least first. */
export const ROLES = ['viewer', 'operator', 'manager'] as const;
export type Role = (typeof ROLES)[number];

/** The organization every printer of the server belongs to. */
const ORG = 'local';

/**
 * The resource kind of the server's file storages. A role on a printer does
 * not reach it: without one a person can start what a printer already holds
 * and cannot upload a file.
 */
const STORAGE = 'storage';

/**
 * The resource kind of the extensions. Viewer on it lets a person open an
 * extension's page, such as their own usage in Usage Accounting.
 */
const EXTENSIONS = 'sink';

/** What one person holds directly: a role on the organization and on printers. */
export interface Access {
  /** The role on the whole organization, undefined for none. */
  readonly org: Role | undefined;
  /** The role on the server's file storage, undefined for none. */
  readonly storage: Role | undefined;
  /** The role on the extensions, undefined for none. */
  readonly extensions: Role | undefined;
  /** The role on each printer, by the printer's id. */
  readonly printers: Readonly<Record<string, Role>>;
}

/** Where a role is given: the whole server, the file storage, the extensions, or one printer. */
export type Where = 'org' | 'storage' | 'extensions' | { printer: string };

/** The host's name for where a group's role is given. */
const objectOf = (
  where: Where,
): { object_type: 'org' | 'resource_kind' | 'device'; object_id: string } => {
  if (where === 'org') return { object_type: 'org', object_id: ORG };
  if (where === 'storage') {
    return { object_type: 'resource_kind', object_id: STORAGE };
  }
  if (where === 'extensions') {
    return { object_type: 'resource_kind', object_id: EXTENSIONS };
  }

  return { object_type: 'device', object_id: where.printer };
};

const roleOf = (relation: string): Role | undefined =>
  ROLES.find((role) => role === relation);

/** The routes and the grants, bound onto the host's client. */
export const directoryOn = (host: ModuleHost) => {
  const routes = bind(host.client);
  const core = host.client;
  const signal = host.signal;

  /** Replaces the role a person holds on one object: the old ones go, then the new one is written. */
  const setRole = async (
    objectType: 'org' | 'device' | 'resource_kind',
    objectId: string,
    subject: string,
    held: Role | undefined,
    next: Role | undefined,
  ): Promise<void> => {
    if (held === next) return;
    if (next !== undefined) {
      // The new role is written before the old one is withdrawn, so a
      // refusal leaves the person with what they had.
      await core.writeGrant(
        {
          path: { object_type: objectType, object_id: objectId },
          body: { relation: next, subject },
        },
        signal,
      );
    }
    if (held !== undefined) {
      await core.withdrawGrant(
        {
          path: { object_type: objectType, object_id: objectId },
          query: { relation: held, subject },
        },
        signal,
      );
    }
  };

  return {
    status: () => routes.readStatus({}, signal),
    people: async () => (await routes.listPeople({}, signal)).people,
    groups: async () => (await routes.listGroups({}, signal)).groups,
    addPerson: (subject: string, name: string) =>
      routes.addPerson({ body: { subject, name } }, signal),
    removePerson: (subject: string) =>
      routes.removePerson({ path: { subject } }, signal),
    setGroup: (subject: string, groupId: number | null) =>
      routes.setPersonGroup(
        { path: { subject }, body: { group_id: groupId } },
        signal,
      ),
    addGroup: (name: string) => routes.addGroup({ body: { name } }, signal),
    deleteGroup: (id: number) => routes.deleteGroup({ path: { id } }, signal),
    sync: () => routes.syncProvider({}, signal),

    /** What a group gives its members, by object. */
    groupAccess: async (id: number): Promise<Access> => {
      const held = await routes.readGroupAccess({ path: { id } }, signal);
      let org: Role | undefined;
      let storage: Role | undefined;
      let extensions: Role | undefined;
      const printers: Record<string, Role> = {};
      for (const row of held.access) {
        const role = roleOf(row.role);
        if (role === undefined) continue;
        if (row.object_type === 'org') org = role;
        else if (row.object_type === 'device') printers[row.object_id] = role;
        else if (row.object_id === EXTENSIONS) extensions = role;
        else storage = role;
      }

      return { org, storage, extensions, printers };
    },
    /** Gives a group a role on one object, or takes it away. It writes no grant: `applyPlan` does. */
    setGroupRole: (id: number, where: Where, role: Role | undefined) =>
      routes.setGroupAccess(
        { path: { id }, body: { ...objectOf(where), role: role ?? '' } },
        signal,
      ),
    /** How many grants wait to be written or withdrawn for the groups' members. */
    pending: async (): Promise<number> => {
      const plan = await routes.readAccessPlan({}, signal);

      return plan.add.length + plan.remove.length;
    },
    /**
     * Carries the plan out as the person signed in: writes each grant the
     * groups' members need, then withdraws each they no longer have through
     * a group, and reports every one back. The new grants go first, so a
     * person whose role changed is never left without one. A refusal stops
     * it, and what was done stays done and recorded.
     */
    applyPlan: async (): Promise<number> => {
      const plan = await routes.readAccessPlan({}, signal);
      for (const grant of plan.add) {
        await core.writeGrant(
          {
            path: {
              object_type: grant.object_type,
              object_id: grant.object_id,
            },
            body: { relation: grant.role, subject: grant.subject },
          },
          signal,
        );
        await routes.recordAppliedGrant({ body: grant }, signal);
      }
      for (const grant of plan.remove) {
        await core.withdrawGrant(
          {
            path: {
              object_type: grant.object_type,
              object_id: grant.object_id,
            },
            query: { relation: grant.role, subject: grant.subject },
          },
          signal,
        );
        await routes.recordAppliedGrant(
          { body: { ...grant, withdrawn: true } },
          signal,
        );
      }

      return plan.add.length + plan.remove.length;
    },

    /**
     * What a person holds directly, read from the host. The listing by
     * subject answers only printers, so the organization and the file
     * storage are read from their own listings.
     */
    access: async (subject: string): Promise<Access> => {
      const on = async (
        objectType: 'org' | 'resource_kind',
        objectId: string,
      ): Promise<Role | undefined> => {
        const written = await core.listGrants(
          { path: { object_type: objectType, object_id: objectId } },
          signal,
        );

        return (written.items ?? [])
          .filter((grant) => grant.subject === subject)
          .map((grant) => roleOf(grant.relation))
          .find((role) => role !== undefined);
      };

      const [held, org, storage, extensions] = await Promise.all([
        core.listSubjectDirectGrants({ path: { subject } }, signal),
        on('org', ORG),
        on('resource_kind', STORAGE),
        on('resource_kind', EXTENSIONS),
      ]);
      const printers: Record<string, Role> = {};
      for (const grant of held.items ?? []) {
        const role = roleOf(grant.relation);
        const [type, id] = grant.object.split(':');
        if (role !== undefined && type === 'device' && id !== undefined) {
          printers[id] = role;
        }
      }

      return { org, storage, extensions, printers };
    },
    setExtensionsRole: (
      subject: string,
      held: Role | undefined,
      next: Role | undefined,
    ) => setRole('resource_kind', EXTENSIONS, subject, held, next),
    setStorageRole: (
      subject: string,
      held: Role | undefined,
      next: Role | undefined,
    ) => setRole('resource_kind', STORAGE, subject, held, next),
    setOrgRole: (
      subject: string,
      held: Role | undefined,
      next: Role | undefined,
    ) => setRole('org', ORG, subject, held, next),
    setPrinterRole: (
      subject: string,
      printer: string,
      held: Role | undefined,
      next: Role | undefined,
    ) => setRole('device', printer, subject, held, next),
  };
};
