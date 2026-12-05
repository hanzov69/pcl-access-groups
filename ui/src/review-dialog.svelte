<!--
  The one way a grant of the plan is applied. It lists every grant to be
  withdrawn and every grant to be written, each with the person, the object in
  words and the role, and applies nothing until the administrator confirms.

  The page hands it the rows it read and applies exactly those: the plan is
  not read again between the review and the confirm, so what is written is
  what was shown.

  It stays open while the grants are applied, to say how far along it is, and
  afterwards, to list each one that could not be applied and why.
-->
<script lang="ts">
  import { describeFault } from '@prusa/connect-ui/i18n';
  import {
    Button,
    Dialog,
    DIALOG_BODY,
    DIALOG_SCROLLS,
    DialogContent,
    DialogDescription,
    DialogFooter,
    DialogHeader,
    DialogTitle,
    Progress,
    Table,
    TableBody,
    TableCell,
    TableHead,
    TableHeader,
    TableRow,
  } from '@prusa/connect-ui/primitives';

  import type { Failure, Outcome, Plan, Planned } from './api';
  import { heldHost } from './host';
  import { OWN_MODULE } from './own-module';

  let {
    plan,
    done,
    outcome,
    waiting,
    where,
    onconfirm,
    onnext,
    onclose,
  }: {
    /** The grants shown; the dialog is open while there are some. */
    plan: Plan | undefined;
    /** How many have been tried, while they are applied. */
    done: number | undefined;
    /** How applying went, once it ended. */
    outcome: Outcome | undefined;
    /** How many grants still wait after applying. */
    waiting: number;
    /** The object of a grant, in words. */
    where: (grant: Planned) => string;
    onconfirm: () => void;
    /** Shows the grants that still wait. */
    onnext: () => void;
    onclose: () => void;
  } = $props();

  const t = heldHost().t;

  const shown = $derived(
    plan === undefined ? 0 : plan.remove.length + plan.add.length,
  );
  const applying = $derived(done !== undefined);

  const who = (grant: Planned): string =>
    grant.name === '' ? grant.subject.replace(/^user:/, '') : grant.name;

  const why = (failure: Failure): string => {
    if (failure.kind === 'left') return t('access-groups.review.left');
    const fault = describeFault(failure.thrown);

    return fault.detail === undefined
      ? fault.title
      : `${fault.title} ${fault.detail}`;
  };
</script>

{#snippet rows(title: string, grants: readonly Planned[])}
  {#if grants.length > 0}
    <section class="flex flex-col gap-2">
      <h3 class="text-sm font-medium">{title}</h3>
      <Table>
        <TableHeader>
          <TableRow>
            <TableHead>{t('access-groups.review.person')}</TableHead>
            <TableHead>{t('access-groups.review.where')}</TableHead>
            <TableHead>{t('access-groups.col.role')}</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          {#each grants as grant (`${grant.subject} ${grant.object_type} ${grant.object_id} ${grant.role}`)}
            <TableRow>
              <TableCell class="whitespace-normal">
                {who(grant)}
                <span class="block font-mono text-xs text-muted-foreground"
                  >{grant.subject}</span
                >
              </TableCell>
              <TableCell class="whitespace-normal">{where(grant)}</TableCell>
              <TableCell>{t(`access-groups.role.${grant.role}`)}</TableCell>
            </TableRow>
          {/each}
        </TableBody>
      </Table>
    </section>
  {/if}
{/snippet}

<Dialog
  open={plan !== undefined}
  onOpenChange={(next: boolean) => {
    // It cannot be shut while grants are being written.
    if (!next && !applying) onclose();
  }}
>
  <!-- The panel is portalled, so it carries the module's name for its
       utilities. -->
  <DialogContent
    size="lg"
    class={DIALOG_SCROLLS}
    data-module={OWN_MODULE}
    showCloseButton={!applying}
  >
    <DialogHeader>
      <DialogTitle>{t('access-groups.review.title')}</DialogTitle>
      <DialogDescription>
        {#if outcome !== undefined}
          {t('access-groups.review.applied', { n: outcome.applied })}
        {:else if plan !== undefined && plan.total > shown}
          {t('access-groups.review.first', { n: shown, total: plan.total })}
        {:else}
          {t('access-groups.review.note')}
        {/if}
      </DialogDescription>
    </DialogHeader>

    <div class={['flex flex-col gap-4', DIALOG_BODY]}>
      {#if outcome !== undefined}
        {#if outcome.failed.length > 0}
          <p class="text-sm font-medium text-destructive">
            {t('access-groups.review.failed', { n: outcome.failed.length })}
          </p>
          <ul class="flex flex-col gap-2 text-sm">
            {#each outcome.failed as failure, index (index)}
              <li>
                {t(
                  failure.withdrawn
                    ? 'access-groups.review.failedWithdraw'
                    : 'access-groups.review.failedAdd',
                  {
                    name: who(failure.grant),
                    where: where(failure.grant),
                    role: t(`access-groups.role.${failure.grant.role}`),
                  },
                )}
                <span class="block text-muted-foreground">{why(failure)}</span>
              </li>
            {/each}
          </ul>
        {/if}
        {#if waiting > 0}
          <p class="text-sm">
            {t('access-groups.review.more', { n: waiting })}
          </p>
        {/if}
      {:else if plan !== undefined}
        {#if done !== undefined}
          <div class="flex flex-col gap-2">
            <Progress value={done} max={shown} />
            <p class="text-sm text-muted-foreground" aria-live="polite">
              {t('access-groups.review.progress', { done, of: shown })}
            </p>
          </div>
        {/if}
        {@render rows(
          t('access-groups.review.withdraw', { n: plan.remove.length }),
          plan.remove,
        )}
        {@render rows(
          t('access-groups.review.add', { n: plan.add.length }),
          plan.add,
        )}
      {/if}
    </div>

    <DialogFooter>
      {#if outcome !== undefined}
        <Button type="button" variant="secondary" onclick={onclose}>
          {t('access-groups.review.close')}
        </Button>
        {#if waiting > 0}
          <Button type="button" onclick={onnext}>
            {t('access-groups.review.next')}
          </Button>
        {/if}
      {:else}
        <Button
          type="button"
          variant="secondary"
          disabled={applying}
          onclick={onclose}
        >
          {t('access-groups.review.cancel')}
        </Button>
        <Button
          type="button"
          disabled={applying || shown === 0}
          onclick={onconfirm}
        >
          {t('access-groups.review.confirm', { n: shown })}
        </Button>
      {/if}
    </DialogFooter>
  </DialogContent>
</Dialog>
