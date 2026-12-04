<!--
  The one page of the module: the people who can sign in, the group each is
  in, and what each may do on the printers. On a server that signs people in
  through an identity provider this is the only place they are listed.

  The host decides who may read the page and who may change it. What a person
  may do on a printer is written through the host's own grants API as the
  person signed in, so only an administrator's change is taken.
-->
<script lang="ts">
  import { describeFault, formatDateTime } from '@prusa/connect-ui/i18n';
  import {
    Banner,
    Button,
    Card,
    CardContent,
    FaultAlert,
    Input,
    PageHeader,
    Select,
    SelectContent,
    SelectItem,
    SelectTrigger,
    SelectValue,
    Skeleton,
    Table,
    TableBody,
    TableCell,
    TableHead,
    TableHeader,
    TableRow,
    ToggleGroup,
    ToggleGroupItem,
  } from '@prusa/connect-ui/primitives';

  import {
    type Access,
    directoryOn,
    type Group,
    type Person,
    type Role,
    ROLES,
    type Status,
  } from './api';
  import { heldHost } from './host';

  const host = heldHost();
  const t = host.t;
  const directory = directoryOn(host);

  const VIEWS = ['people', 'groups'] as const;
  /** The select value that stands for nothing. A select takes no empty value. */
  const NONE = '-';

  type View = (typeof VIEWS)[number];

  let view = $state<View>('people');
  let status = $state.raw<Status | undefined>(undefined);
  let people = $state.raw<readonly Person[] | undefined>(undefined);
  let groups = $state.raw<readonly Group[]>([]);
  let fault = $state.raw<unknown>(undefined);
  let busy = $state(false);

  /** The person whose access is open, and what they hold. */
  let open = $state<string | undefined>(undefined);
  let access = $state.raw<Access | undefined>(undefined);

  /** The group whose access is open, and what it gives. */
  let openGroup = $state<number | undefined>(undefined);
  let groupAccess = $state.raw<Access | undefined>(undefined);
  /** How many grants wait to be written or withdrawn for the groups' members. */
  let pending = $state(0);

  let adding = $state({ subject: '', name: '' });
  let naming = $state('');

  /** Whether the person is shown everybody and may change things. */
  const admin = $derived(status?.sees_all ?? false);

  const printers = $derived(
    [...host.fleet.devices].sort((a, b) => a.name.localeCompare(b.name)),
  );

  const run = async (work: () => Promise<void>): Promise<void> => {
    busy = true;
    fault = undefined;
    try {
      await work();
    } catch (thrown) {
      if (!host.signal.aborted) fault = thrown;
    } finally {
      busy = false;
    }
  };

  const readAll = async (): Promise<void> => {
    [status, people, groups, pending] = await Promise.all([
      directory.status(),
      directory.people(),
      directory.groups(),
      directory.pending(),
    ]);
  };

  $effect(() => {
    void run(readAll);
  });

  /**
   * One write, then what it changed for the groups' members is written on
   * the server, then everything is read again. The person who made the change
   * is here to carry it out, so it is not left waiting.
   */
  const write = (work: () => Promise<unknown>): Promise<void> =>
    run(async () => {
      try {
        await work();
        await directory.applyPlan();
      } finally {
        await readAll();
        if (open !== undefined) access = await directory.access(open);
      }
    });

  /** Carries out what is waiting, for changes nobody was here to apply. */
  const applyPending = (): Promise<void> =>
    run(async () => {
      try {
        await directory.applyPlan();
      } finally {
        await readAll();
      }
    });

  const showGroupAccess = (id: number): Promise<void> =>
    run(async () => {
      if (openGroup === id) {
        openGroup = undefined;
        groupAccess = undefined;

        return;
      }
      groupAccess = await directory.groupAccess(id);
      openGroup = id;
    });

  /** One change of a group's role, applied to its members, then read again. */
  const groupGrant = (
    id: number,
    work: () => Promise<unknown>,
  ): Promise<void> =>
    run(async () => {
      try {
        await work();
        await directory.applyPlan();
      } finally {
        groupAccess = await directory.groupAccess(id);
        pending = await directory.pending();
      }
    });

  const showAccess = (subject: string): Promise<void> =>
    run(async () => {
      if (open === subject) {
        open = undefined;
        access = undefined;

        return;
      }
      access = await directory.access(subject);
      open = subject;
    });

  /** One change of role, then what the person holds again. */
  const grant = (subject: string, work: () => Promise<void>): Promise<void> =>
    run(async () => {
      try {
        await work();
      } finally {
        access = await directory.access(subject);
      }
    });

  const addPerson = async (event: SubmitEvent): Promise<void> => {
    event.preventDefault();
    if (adding.subject.trim() === '') return;
    await write(() => directory.addPerson(adding.subject, adding.name));
    if (fault === undefined) adding = { subject: '', name: '' };
  };

  const addGroup = async (event: SubmitEvent): Promise<void> => {
    event.preventDefault();
    if (naming.trim() === '') return;
    await write(() => directory.addGroup(naming));
    if (fault === undefined) naming = '';
  };

  const shown = (person: Person): string =>
    person.name === '' ? person.subject.replace(/^user:/, '') : person.name;

  const groupItems = $derived([
    { value: NONE, label: t('access-groups.people.noGroup') },
    ...groups.map((group) => ({ value: String(group.id), label: group.name })),
  ]);

  const roleItems = [
    { value: NONE, label: t('access-groups.role.none') },
    ...ROLES.map((role) => ({
      value: role,
      label: t(`access-groups.role.${role}`),
    })),
  ];

  const roleOf = (value: string): Role | undefined =>
    ROLES.find((role) => role === value);

  const typed = (event: Event): string =>
    (event.currentTarget as HTMLInputElement).value;
</script>

{#snippet roleSelect(
  held: Role | undefined,
  label: string,
  pick: (next: Role | undefined) => void,
)}
  <Select
    value={held ?? NONE}
    onValueChange={(next: string) => pick(roleOf(next))}
    items={roleItems}
    disabled={busy}
  >
    <SelectTrigger size="sm" aria-label={label} class="w-fit">
      <SelectValue />
    </SelectTrigger>
    <SelectContent aria-label={label}>
      {#each roleItems as item (item.value)}
        <SelectItem value={item.value}>{item.label}</SelectItem>
      {/each}
    </SelectContent>
  </Select>
{/snippet}

<div class="flex flex-col gap-6">
  <PageHeader title={t('access-groups.page.title')}>
    {#snippet actions()}
      {#if status && admin && status.provider !== ''}
        <Button
          variant="secondary"
          size="sm"
          disabled={busy}
          onclick={() => void write(() => directory.sync())}
          >{t('access-groups.sync.now')}</Button
        >
      {/if}
    {/snippet}
  </PageHeader>

  <ToggleGroup
    type="single"
    aria-label={t('access-groups.view.label')}
    value={view}
    onValueChange={(value: string) => value && (view = value as View)}
  >
    {#each VIEWS as item (item)}
      <ToggleGroupItem value={item}
        >{t(`access-groups.view.${item}`)}</ToggleGroupItem
      >
    {/each}
  </ToggleGroup>

  {#if status}
    {#if status.sync_error !== ''}
      <Banner tone="warning"
        >{t('access-groups.sync.failed', { why: status.sync_error })}</Banner
      >
    {/if}
    <p class="text-sm text-muted-foreground">
      {#if status.provider === ''}
        {t('access-groups.sync.none')}
      {:else if status.synced_at === ''}
        {t('access-groups.sync.never', { provider: status.provider })}
      {:else}
        {t('access-groups.sync.last', {
          provider: status.provider,
          when: formatDateTime(new Date(status.synced_at)),
        })}
      {/if}
    </p>
  {/if}

  {#if status && !admin}
    <p class="text-sm text-muted-foreground">{t('access-groups.own.note')}</p>
  {/if}

  {#if pending > 0}
    <Banner tone="warning">
      {t('access-groups.pending.note', { n: pending })}
      <Button variant="link" disabled={busy} onclick={() => void applyPending()}
        >{t('access-groups.pending.apply')}</Button
      >
    </Banner>
  {/if}

  {#if fault !== undefined}
    <FaultAlert fault={describeFault(fault)} />
  {/if}

  {#if view === 'people'}
    <Card>
      <CardContent class="flex flex-col gap-4">
        {#if admin}
          <form
            class="flex flex-wrap items-center gap-2"
            onsubmit={(event) => void addPerson(event)}
          >
            <Input
              name="subject"
              autocomplete="off"
              class="w-48"
              aria-label={t('access-groups.people.subject')}
              placeholder={t('access-groups.people.subject')}
              value={adding.subject}
              oninput={(e: Event) => (adding.subject = typed(e))}
            />
            <Input
              name="name"
              autocomplete="off"
              class="w-56"
              aria-label={t('access-groups.people.name')}
              placeholder={t('access-groups.people.name')}
              value={adding.name}
              oninput={(e: Event) => (adding.name = typed(e))}
            />
            <Button
              type="submit"
              size="md"
              disabled={busy || adding.subject.trim() === ''}
              >{t('access-groups.people.add')}</Button
            >
          </form>
        {/if}

        {#if people === undefined}
          <Skeleton class="h-32" />
        {:else if people.length === 0}
          <p class="text-sm text-muted-foreground">
            {t('access-groups.people.empty')}
          </p>
        {:else}
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>{t('access-groups.col.name')}</TableHead>
                <TableHead>{t('access-groups.col.signIn')}</TableHead>
                <TableHead>{t('access-groups.col.source')}</TableHead>
                <TableHead>{t('access-groups.col.group')}</TableHead>
                <TableHead></TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {#each people as person (person.subject)}
                <TableRow>
                  <TableCell>{shown(person)}</TableCell>
                  <TableCell class="font-mono text-sm"
                    >{person.subject}</TableCell
                  >
                  <TableCell
                    >{t(`access-groups.source.${person.source}`)}</TableCell
                  >
                  <TableCell>
                    <Select
                      value={person.group ? String(person.group.id) : NONE}
                      onValueChange={(next: string) =>
                        void write(() =>
                          directory.setGroup(
                            person.subject,
                            next === NONE ? null : Number(next),
                          ),
                        )}
                      items={groupItems}
                      disabled={busy || !admin || groups.length === 0}
                    >
                      <SelectTrigger
                        size="sm"
                        aria-label={t('access-groups.people.groupOf', {
                          name: shown(person),
                        })}
                        class="w-fit"
                      >
                        <SelectValue />
                      </SelectTrigger>
                      <SelectContent
                        aria-label={t('access-groups.people.groupOf', {
                          name: shown(person),
                        })}
                      >
                        {#each groupItems as item (item.value)}
                          <SelectItem value={item.value}
                            >{item.label}</SelectItem
                          >
                        {/each}
                      </SelectContent>
                    </Select>
                  </TableCell>
                  <TableCell class="text-end whitespace-nowrap">
                    {#if admin}
                      <Button
                        variant="ghost"
                        size="sm"
                        disabled={busy}
                        onclick={() => void showAccess(person.subject)}
                        >{t(
                          open === person.subject
                            ? 'access-groups.people.hide'
                            : 'access-groups.people.access',
                        )}</Button
                      >
                      {#if person.source === 'manual' || person.source === 'seen'}
                        <Button
                          variant="ghost"
                          size="sm"
                          aria-label={t('access-groups.people.removeOf', {
                            name: shown(person),
                          })}
                          disabled={busy}
                          onclick={() =>
                            void write(() =>
                              directory.removePerson(person.subject),
                            )}>{t('access-groups.people.remove')}</Button
                        >
                      {/if}
                    {/if}
                  </TableCell>
                </TableRow>
                {#if open === person.subject && access}
                  {@const held = access}
                  <TableRow>
                    <TableCell colspan={5} class="whitespace-normal">
                      <div class="flex max-w-3xl flex-col gap-3 py-2">
                        <h2 class="font-medium">
                          {t('access-groups.access.title', {
                            name: shown(person),
                          })}
                        </h2>
                        <p
                          class="text-sm whitespace-normal text-muted-foreground"
                        >
                          {t('access-groups.access.note')}
                        </p>
                        <Table>
                          <TableHeader>
                            <TableRow>
                              <TableHead
                                >{t('access-groups.col.printer')}</TableHead
                              >
                              <TableHead
                                >{t('access-groups.col.role')}</TableHead
                              >
                            </TableRow>
                          </TableHeader>
                          <TableBody>
                            <TableRow>
                              <TableCell class="font-medium"
                                >{t(
                                  'access-groups.access.everywhere',
                                )}</TableCell
                              >
                              <TableCell>
                                {@render roleSelect(
                                  held.org,
                                  t('access-groups.access.roleOn', {
                                    name: shown(person),
                                    where: t('access-groups.access.everywhere'),
                                  }),
                                  (next) =>
                                    void grant(person.subject, () =>
                                      directory.setOrgRole(
                                        person.subject,
                                        held.org,
                                        next,
                                      ),
                                    ),
                                )}
                              </TableCell>
                            </TableRow>
                            <TableRow>
                              <TableCell class="font-medium"
                                >{t('access-groups.access.storage')}</TableCell
                              >
                              <TableCell>
                                {@render roleSelect(
                                  held.storage,
                                  t('access-groups.access.roleOn', {
                                    name: shown(person),
                                    where: t('access-groups.access.storage'),
                                  }),
                                  (next) =>
                                    void grant(person.subject, () =>
                                      directory.setStorageRole(
                                        person.subject,
                                        held.storage,
                                        next,
                                      ),
                                    ),
                                )}
                              </TableCell>
                            </TableRow>
                            <TableRow>
                              <TableCell class="font-medium"
                                >{t(
                                  'access-groups.access.extensions',
                                )}</TableCell
                              >
                              <TableCell>
                                {@render roleSelect(
                                  held.extensions,
                                  t('access-groups.access.roleOn', {
                                    name: shown(person),
                                    where: t('access-groups.access.extensions'),
                                  }),
                                  (next) =>
                                    void grant(person.subject, () =>
                                      directory.setExtensionsRole(
                                        person.subject,
                                        held.extensions,
                                        next,
                                      ),
                                    ),
                                )}
                              </TableCell>
                            </TableRow>
                            {#each printers as printer (printer.id)}
                              <TableRow>
                                <TableCell>{printer.name}</TableCell>
                                <TableCell>
                                  {@render roleSelect(
                                    held.printers[printer.id],
                                    t('access-groups.access.roleOn', {
                                      name: shown(person),
                                      where: printer.name,
                                    }),
                                    (next) =>
                                      void grant(person.subject, () =>
                                        directory.setPrinterRole(
                                          person.subject,
                                          printer.id,
                                          held.printers[printer.id],
                                          next,
                                        ),
                                      ),
                                  )}
                                </TableCell>
                              </TableRow>
                            {/each}
                          </TableBody>
                        </Table>
                      </div>
                    </TableCell>
                  </TableRow>
                {/if}
              {/each}
            </TableBody>
          </Table>
        {/if}
      </CardContent>
    </Card>
  {:else}
    <Card>
      <CardContent class="flex flex-col gap-4">
        {#if admin}
          <form class="flex gap-2" onsubmit={(event) => void addGroup(event)}>
            <Input
              name="group"
              autocomplete="off"
              class="w-64"
              aria-label={t('access-groups.groups.name')}
              placeholder={t('access-groups.groups.name')}
              value={naming}
              oninput={(e: Event) => (naming = typed(e))}
            />
            <Button
              type="submit"
              size="md"
              disabled={busy || naming.trim() === ''}
              >{t('access-groups.groups.add')}</Button
            >
          </form>
        {/if}

        {#if groups.length === 0}
          <p class="text-sm text-muted-foreground">
            {t('access-groups.groups.empty')}
          </p>
        {:else}
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>{t('access-groups.col.name')}</TableHead>
                <TableHead>{t('access-groups.col.source')}</TableHead>
                <TableHead class="text-end"
                  >{t('access-groups.col.members')}</TableHead
                >
                <TableHead></TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {#each groups as group (group.id)}
                <TableRow>
                  <TableCell>{group.name}</TableCell>
                  <TableCell
                    >{t(
                      `access-groups.source.group.${group.source}`,
                    )}</TableCell
                  >
                  <TableCell class="text-end">{group.members}</TableCell>
                  <TableCell class="text-end whitespace-nowrap">
                    {#if admin}
                      <Button
                        variant="ghost"
                        size="sm"
                        disabled={busy}
                        onclick={() => void showGroupAccess(group.id)}
                        >{t(
                          openGroup === group.id
                            ? 'access-groups.people.hide'
                            : 'access-groups.people.access',
                        )}</Button
                      >
                      {#if group.source === 'manual'}
                        <Button
                          variant="ghost"
                          size="sm"
                          aria-label={t('access-groups.groups.deleteOf', {
                            name: group.name,
                          })}
                          disabled={busy}
                          onclick={() =>
                            void write(() => directory.deleteGroup(group.id))}
                          >{t('access-groups.groups.delete')}</Button
                        >
                      {/if}
                    {/if}
                  </TableCell>
                </TableRow>
                {#if openGroup === group.id && groupAccess}
                  {@const gives = groupAccess}
                  <TableRow>
                    <TableCell colspan={4} class="whitespace-normal">
                      <div class="flex max-w-3xl flex-col gap-3 py-2">
                        <h2 class="font-medium">
                          {t('access-groups.groups.accessTitle', {
                            name: group.name,
                          })}
                        </h2>
                        <p
                          class="text-sm whitespace-normal text-muted-foreground"
                        >
                          {t('access-groups.groups.accessNote')}
                        </p>
                        <Table>
                          <TableHeader>
                            <TableRow>
                              <TableHead
                                >{t('access-groups.col.printer')}</TableHead
                              >
                              <TableHead
                                >{t('access-groups.col.role')}</TableHead
                              >
                            </TableRow>
                          </TableHeader>
                          <TableBody>
                            <TableRow>
                              <TableCell class="font-medium"
                                >{t(
                                  'access-groups.access.everywhere',
                                )}</TableCell
                              >
                              <TableCell>
                                {@render roleSelect(
                                  gives.org,
                                  t('access-groups.access.roleOn', {
                                    name: group.name,
                                    where: t('access-groups.access.everywhere'),
                                  }),
                                  (next) =>
                                    void groupGrant(group.id, () =>
                                      directory.setGroupRole(
                                        group.id,
                                        'org',
                                        next,
                                      ),
                                    ),
                                )}
                              </TableCell>
                            </TableRow>
                            <TableRow>
                              <TableCell class="font-medium"
                                >{t('access-groups.access.storage')}</TableCell
                              >
                              <TableCell>
                                {@render roleSelect(
                                  gives.storage,
                                  t('access-groups.access.roleOn', {
                                    name: group.name,
                                    where: t('access-groups.access.storage'),
                                  }),
                                  (next) =>
                                    void groupGrant(group.id, () =>
                                      directory.setGroupRole(
                                        group.id,
                                        'storage',
                                        next,
                                      ),
                                    ),
                                )}
                              </TableCell>
                            </TableRow>
                            <TableRow>
                              <TableCell class="font-medium"
                                >{t(
                                  'access-groups.access.extensions',
                                )}</TableCell
                              >
                              <TableCell>
                                {@render roleSelect(
                                  gives.extensions,
                                  t('access-groups.access.roleOn', {
                                    name: group.name,
                                    where: t('access-groups.access.extensions'),
                                  }),
                                  (next) =>
                                    void groupGrant(group.id, () =>
                                      directory.setGroupRole(
                                        group.id,
                                        'extensions',
                                        next,
                                      ),
                                    ),
                                )}
                              </TableCell>
                            </TableRow>
                            {#each printers as printer (printer.id)}
                              <TableRow>
                                <TableCell>{printer.name}</TableCell>
                                <TableCell>
                                  {@render roleSelect(
                                    gives.printers[printer.id],
                                    t('access-groups.access.roleOn', {
                                      name: group.name,
                                      where: printer.name,
                                    }),
                                    (next) =>
                                      void groupGrant(group.id, () =>
                                        directory.setGroupRole(
                                          group.id,
                                          { printer: printer.id },
                                          next,
                                        ),
                                      ),
                                  )}
                                </TableCell>
                              </TableRow>
                            {/each}
                          </TableBody>
                        </Table>
                      </div>
                    </TableCell>
                  </TableRow>
                {/if}
              {/each}
            </TableBody>
          </Table>
        {/if}
      </CardContent>
    </Card>
  {/if}
</div>
