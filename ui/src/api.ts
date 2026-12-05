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
export type Warning = Schemas['SyncWarning'];
export type Group = Schemas['Group'];
/** One grant of the plan: a role a person is to gain or to lose on one object. */
export type Planned = Schemas['Grant'];

/**
 * A person as the page draws them. The routes leave fields out for a caller
 * who is another extension. The page is never one, so every field is filled.
 */
export interface Person {
  readonly subject: string;
  readonly name: string;
  readonly source: NonNullable<Schemas['Person']['source']>;
  readonly group: Group | undefined;
}

const personOf = (sent: Schemas['Person']): Person => ({
  subject: sent.subject,
  name: sent.name ?? '',
  source: sent.source ?? 'seen',
  group: sent.group,
});

/** One page of the people, and how many there are in all. */
export interface People {
  readonly people: readonly Person[];
  readonly total: number;
}

/** The roles an administrator hands out here, least first. */
export const ROLES = ['viewer', 'operator', 'manager'] as const;
export type Role = (typeof ROLES)[number];

/** The roles the whole server has. It has no manager. */
export const ORG_ROLES = ['viewer', 'operator'] as const;

/** The grants waiting: the first of them, the withdrawals first, and how many in all. */
export interface Plan {
  readonly remove: readonly Planned[];
  readonly add: readonly Planned[];
  readonly total: number;
}

/**
 * A grant of the plan that was not carried out. `refused` is one the server
 * refused, with what it threw. `left` is one the plan no longer held when it
 * was reported, so no record of it was kept.
 */
export interface Failure {
  readonly grant: Planned;
  readonly withdrawn: boolean;
  readonly kind: 'refused' | 'left';
  readonly thrown?: unknown;
}

/** How applying a plan went. */
export interface Outcome {
  readonly applied: number;
  readonly failed: readonly Failure[];
}

/** How many people one read of the list asks for. */
export const PAGE = 200;

/** How many grants are reported to the module in one request. */
const BATCH = 100;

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

const nameOf = (sent: readonly { grant: Planned }[], subject: string): string =>
  sent.find(({ grant }) => grant.subject === subject)?.grant.name ?? '';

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
    /** One page of the people whose name, sign-in name or address holds `q`. */
    people: async (q: string, offset: number): Promise<People> => {
      const page = await routes.listPeople(
        { query: { q, offset, limit: PAGE } },
        signal,
      );

      return { people: page.people.map(personOf), total: page.total };
    },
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
    /** Reads the provider. `force` applies a read that removes most of what it gave before. */
    sync: (force: boolean) => routes.syncProvider({ body: { force } }, signal),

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
    /** Gives a group a role on one object, or takes it away. It writes no grant: `apply` does. */
    setGroupRole: (id: number, where: Where, role: Role | undefined) =>
      routes.setGroupAccess(
        { path: { id }, body: { ...objectOf(where), role: role ?? '' } },
        signal,
      ),
    /** The grants waiting to be written or withdrawn for the groups' members. */
    plan: (): Promise<Plan> => routes.readAccessPlan({}, signal),
    /**
     * Carries out the grants it is given, as the person signed in, and
     * nothing else: it does not read the plan again, so what is applied is
     * what the person was shown. The withdrawals go first, then the new
     * grants. Each stands alone: one the server refuses is kept for the
     * result and the rest go on. What was done is reported to the module a
     * hundred at a time. `step` is told how many have been tried.
     */
    apply: async (
      plan: Plan,
      step: (done: number) => void,
    ): Promise<Outcome> => {
      const changes = [
        ...plan.remove.map((grant) => ({ grant, withdrawn: true })),
        ...plan.add.map((grant) => ({ grant, withdrawn: false })),
      ];
      const failed: Failure[] = [];
      let waiting: typeof changes = [];
      let applied = 0;

      const report = async (): Promise<void> => {
        if (waiting.length === 0) return;
        const sent = waiting;
        waiting = [];
        const answer = await routes.recordAppliedGrants(
          {
            body: {
              grants: sent.map(({ grant, withdrawn }) => ({
                subject: grant.subject,
                object_type: grant.object_type,
                object_id: grant.object_id,
                role: grant.role,
                withdrawn,
              })),
            },
          },
          signal,
        );
        applied += answer.recorded;
        // The plan changed between the review and the report. The module
        // keeps no record of such a grant, and the person is told.
        for (const left of answer.refused) {
          failed.push({
            grant: { ...left, name: nameOf(sent, left.subject) },
            withdrawn: left.withdrawn ?? false,
            kind: 'left',
          });
        }
      };

      let done = 0;
      try {
        for (const change of changes) {
          if (signal.aborted) break;
          const { grant, withdrawn } = change;
          const path = {
            object_type: grant.object_type,
            object_id: grant.object_id,
          };
          try {
            if (withdrawn) {
              await core.withdrawGrant(
                {
                  path,
                  query: { relation: grant.role, subject: grant.subject },
                },
                signal,
              );
            } else {
              await core.writeGrant(
                {
                  path,
                  body: { relation: grant.role, subject: grant.subject },
                },
                signal,
              );
            }
            waiting.push(change);
          } catch (thrown) {
            failed.push({ grant, withdrawn, kind: 'refused', thrown });
          }
          done += 1;
          step(done);
          if (waiting.length >= BATCH) await report();
        }
      } finally {
        // What was written is reported even when the loop stopped early.
        await report();
      }

      return { applied, failed };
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
