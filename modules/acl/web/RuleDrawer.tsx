import React, { useEffect, useRef, useState } from 'react';
import { useDrawerFlush, useDrawerKeyboard } from '@yanet/core/hooks';
import { ActionKind, ACTION_KIND_LABELS, RuleKind, isFragmentFrag } from '@yanet/core/api/acl';
import { TrashIcon, RuleDrawerHeadActions, RuleDrawerFootActions, ruleDrawerFootMeta } from '@yanet/core/components/draft';
import type { RuleDraft, RuleItem } from './types';
import { emptyDraft } from './types';
import { itemToDraft, defaultCounterName, draftToRule, expandRule, deadReasonText, validPortInput } from './hooks';
import { isValidCidr, isValidDeviceName } from '@yanet/core/utils';
import ChipInput from './ChipInput';
import type { ChipInputHandle } from './ChipInput';
import { DrawerShell } from '@yanet/core/components';

/** Insert any-wildcard CIDRs that aren't already in the chip list. */
const addWildcards = (cidrs: string[]): string[] => {
    const next = [...cidrs];
    if (!next.includes('0.0.0.0/0')) next.push('0.0.0.0/0');
    if (!next.includes('::/0')) next.push('::/0');
    return next;
};

interface RuleDrawerProps {
    open: boolean;
    mode: 'add' | 'edit';
    ruleItem: RuleItem | null;
    /** Prospective index for a new rule (current rule count). Used for the add-mode counter placeholder. */
    nextIndex: number;
    onClose: () => void;
    onSave: (draft: RuleDraft) => void;
    onDelete: (item: RuleItem) => void;
    onDuplicate: (item: RuleItem) => void;
}

/** Imperative handle for flushing pending chip text and applying the drawer from outside. */
export interface RuleDrawerHandle {
    flushAndApply(): boolean;
}

const ALL_KINDS: ActionKind[] = [
    ActionKind.ACTION_KIND_CREATE_STATE,
    ActionKind.ACTION_KIND_CHECK_STATE,
    ActionKind.ACTION_KIND_COUNT,
    ActionKind.ACTION_KIND_LOG,
    ActionKind.ACTION_KIND_PASS,
    ActionKind.ACTION_KIND_DENY,
];

const TERMINAL_KINDS = new Set<ActionKind>([
    ActionKind.ACTION_KIND_PASS,
    ActionKind.ACTION_KIND_DENY,
]);

/** Side drawer for adding/editing an ACL NG rule. */
const RuleDrawer = React.forwardRef<RuleDrawerHandle, RuleDrawerProps>(({
    open,
    mode,
    ruleItem,
    nextIndex,
    onClose,
    onSave,
    onDelete,
    onDuplicate,
}, ref) => {
    const [draft, setDraft] = useState<RuleDraft>(emptyDraft());
    const [isDirty, setIsDirty] = useState(false);
    const deviceNamesRef = useRef<ChipInputHandle>(null);
    const sourceCidrsRef = useRef<ChipInputHandle>(null);
    const dstCidrsRef = useRef<ChipInputHandle>(null);

    useEffect(() => {
        if (open) {
            const initial = ruleItem ? itemToDraft(ruleItem) : emptyDraft();
            setDraft({ ...initial });
            setIsDirty(false);
        }
    }, [open, mode, ruleItem?.id]);

    const updateField = <K extends keyof RuleDraft>(key: K, val: RuleDraft[K]): void => {
        setDraft(prev => ({ ...prev, [key]: val }));
        setIsDirty(true);
    };

    const isL4 = draft.kind === RuleKind.RULE_KIND_L4;
    const validSrc = !isL4 || validPortInput(draft.srcPortRaw);
    const validDst = !isL4 || validPortInput(draft.dstPortRaw);
    const canApply = !!draft.kind && validSrc && validDst;
    const { handleApply } = useDrawerFlush({
        draft,
        setDraft,
        onSave,
        refs: { deviceNames: deviceNamesRef, sourceCidrs: sourceCidrsRef, dstCidrs: dstCidrsRef },
        handleRef: ref,
        canApply,
        open,
    });

    const handleClose = (): void => {
        if (isDirty) {
            const ok = window.confirm('You have unsaved changes. Close anyway?');
            if (!ok) return;
        }
        onClose();
    };

    useDrawerKeyboard({ open, onClose: handleClose, onApply: handleApply, canApply });

    const addAction = (kind: ActionKind): void => {
        updateField('actions', [...draft.actions, kind]);
    };

    const removeAction = (idx: number): void => {
        updateField('actions', draft.actions.filter((_, i) => i !== idx));
    };

    const changeAction = (idx: number, kind: ActionKind): void => {
        const next = [...draft.actions];
        next[idx] = kind;
        updateField('actions', next);
    };

    const terminalIdx = draft.actions.findIndex(k => TERMINAL_KINDS.has(k));
    const hasNoTerminal = draft.actions.length > 0 && terminalIdx === -1;
    const hasUnreachable = terminalIdx !== -1 && terminalIdx < draft.actions.length - 1;

    const draftClassification = canApply ? expandRule(draftToRule(draft)) : undefined;
    const networkHint = 'Only families with both source and destination ranges match.';
    const portHint = isFragmentFrag(draft.fragment)
        ? 'Ports are ignored for non-initial fragments.'
        : 'Empty excludes TCP and UDP. Use 0-65535 for any port.';

    return (
        <DrawerShell
            open={open}
            ariaLabel={mode === 'add' ? 'Add ACL rule' : 'Edit ACL rule'}
            onBackdropClick={handleClose}
            title={<>
                {mode === 'add' ? 'New rule' : (
                    <>Edit rule <span className="yn-drawer__rule-num">#{ruleItem?.index !== undefined ? ruleItem.index + 1 : ''}</span></>
                )}
                {draftClassification?.isDead && (
                    <span
                        className="acl-rule-badge acl-rule-badge--dead"
                        title={deadReasonText(draftClassification)}
                    >
                        dead
                    </span>
                )}
                {draftClassification?.isL2 && !draftClassification.isDead && (
                    <span
                        className="acl-rule-badge acl-rule-badge--l2"
                        title="No IP filter — matches L2 frames per VLAN/device"
                    >
                        L2
                    </span>
                )}
            </>}
            headActions={<RuleDrawerHeadActions
                showEditActions={mode === 'edit' && !!ruleItem}
                onDuplicate={() => { if (ruleItem) onDuplicate(ruleItem); }}
                onDelete={() => { if (ruleItem) onDelete(ruleItem); }}
                deleteIcon={<TrashIcon />}
                onClose={handleClose}
            />}
            footMeta={ruleDrawerFootMeta(mode, ruleItem)}
            footActions={<RuleDrawerFootActions
                onCancel={handleClose}
                onApply={handleApply}
                applyDisabled={!canApply}
            />}
        >
            <label className="yn-field">
                <span className="yn-field__label">Rule kind</span>
                <select className="yn-input" value={draft.kind ?? 0}
                    onChange={event => updateField('kind', Number(event.target.value) as RuleKind)}>
                    <option value={0} disabled>Select a rule kind</option>
                    <option value={RuleKind.RULE_KIND_L2}>L2 · Device and VLAN</option>
                    <option value={RuleKind.RULE_KIND_L3}>L3 · Add IP address pairs</option>
                    <option value={RuleKind.RULE_KIND_L4}>L4 · Add transport conditions</option>
                </select>
            </label>
            <section className="yn-section">
                <div className="yn-section-h">Actions</div>
                <div className="yn-section__body">
                    <div className="yn-field">
                        <label className="yn-field__label">
                            Action chain
                            <span className="yn-field__count">{draft.actions.length} step{draft.actions.length !== 1 ? 's' : ''}</span>
                        </label>
                        <div className="acl-action-editor">
                            {draft.actions.map((kind, idx) => (
                                <div key={idx} className="acl-action-row">
                                    <span className="acl-action-row__idx">{idx + 1}.</span>
                                    <select
                                        className="yn-input acl-action-select"
                                        value={kind}
                                        onChange={e => changeAction(idx, parseInt(e.target.value, 10) as ActionKind)}
                                    >
                                        {ALL_KINDS.map(k => (
                                            <option key={k} value={k}>
                                                {ACTION_KIND_LABELS[k]}
                                            </option>
                                        ))}
                                    </select>
                                    <button
                                        type="button"
                                        className="yn-icon-btn yn-icon-btn--danger"
                                        onClick={() => removeAction(idx)}
                                        aria-label={`Remove step ${idx + 1}`}
                                        title="Remove step"
                                    >
                                        ×
                                    </button>
                                </div>
                            ))}
                            <div className="acl-action-add-row">
                                {ALL_KINDS.map(kind => (
                                    <button
                                        key={kind}
                                        type="button"
                                        className="yn-btn yn-btn--ghost acl-action-preset"
                                        onClick={() => addAction(kind)}
                                    >
                                        + {ACTION_KIND_LABELS[kind]}
                                    </button>
                                ))}
                            </div>
                        </div>
                        {hasNoTerminal && (
                            <span className="yn-field__hint acl-hint--warn">
                                No terminal action (pass/deny) — traffic will fall through.
                            </span>
                        )}
                        {hasUnreachable && (
                            <span className="yn-field__hint acl-hint--warn">
                                Steps after step {terminalIdx + 1} are unreachable.
                            </span>
                        )}
                    </div>
                    <div className="yn-field">
                        <label className="yn-field__label">
                            Counter <span className="yn-field__optional">optional</span>
                        </label>
                        <input
                            className="yn-input"
                            placeholder={mode === 'edit' && ruleItem !== null
                                ? `${defaultCounterName(ruleItem.index)} (default)`
                                : `${defaultCounterName(nextIndex)} (default)`}
                            value={draft.counter}
                            onChange={e => updateField('counter', e.target.value)}
                        />
                        <span className="yn-field__hint">
                            Counter name shown in the table's Counter column.
                            {ruleItem !== null
                                ? ' Leave empty to use the auto-assigned default name (shifts with rule position).'
                                : ' Leave empty to use the auto-assigned default name.'}
                        </span>
                    </div>
                </div>
            </section>

            {draft.kind !== RuleKind.RULE_KIND_L2 && <section className="yn-section">
                <div className="yn-section-h">Match — addresses</div>
                <div className="yn-section__body">
                    <div className="yn-fgrid">
                        <div className="yn-field">
                            <label className="yn-field__label">
                                Sources
                                <div className="acl-field-label-actions">
                                    <button
                                        type="button"
                                        className="yn-btn yn-btn--ghost yn-btn--sm acl-any-btn"
                                        onClick={() => {
                                            updateField('sourceCidrs', addWildcards(draft.sourceCidrs));
                                        }}
                                        title="Add 0.0.0.0/0 and ::/0"
                                    >
                                        + any
                                    </button>
                                    <span className="yn-field__count">{draft.sourceCidrs.length}</span>
                                </div>
                            </label>
                            <ChipInput
                                ref={sourceCidrsRef}
                                value={draft.sourceCidrs}
                                onChange={v => updateField('sourceCidrs', v)}
                                placeholder="10.0.0.0/8…"
                                kind="cidr"
                                validator={isValidCidr}
                            />
                            <span className="yn-field__hint">{networkHint}</span>
                        </div>
                        <div className="yn-field">
                            <label className="yn-field__label">
                                Destinations
                                <div className="acl-field-label-actions">
                                    <button
                                        type="button"
                                        className="yn-btn yn-btn--ghost yn-btn--sm acl-any-btn"
                                        onClick={() => {
                                            updateField('dstCidrs', addWildcards(draft.dstCidrs));
                                        }}
                                        title="Add 0.0.0.0/0 and ::/0"
                                    >
                                        + any
                                    </button>
                                    <span className="yn-field__count">{draft.dstCidrs.length}</span>
                                </div>
                            </label>
                            <ChipInput
                                ref={dstCidrsRef}
                                value={draft.dstCidrs}
                                onChange={v => updateField('dstCidrs', v)}
                                placeholder="192.168.0.0/16…"
                                kind="cidr"
                                validator={isValidCidr}
                            />
                            <span className="yn-field__hint">{networkHint}</span>
                        </div>
                    </div>
                </div>
            </section>}

            {isL4 && <section className="yn-section">
                <div className="yn-section-h">Match — ports and protocols</div>
                <div className="yn-section__body">
                    <div className="yn-fgrid">
                        <div className="yn-field">
                            <label className="yn-field__label">Src port ranges</label>
                            <input
                                className="yn-input yn-input--mono"
                                placeholder="0-65535"
                                aria-invalid={!validSrc}
                                value={draft.srcPortRaw}
                                onChange={e => updateField('srcPortRaw', e.target.value)}
                            />
                            {!validSrc && <span role="alert">Enter ports from 0 to 65535 or ascending ranges, separated by commas.</span>}
                            <span className="yn-field__hint">e.g. <code>80</code>, <code>80-90</code>, <code>80, 443</code>. {portHint}</span>
                        </div>
                        <div className="yn-field">
                            <label className="yn-field__label">Dst port ranges</label>
                            <input
                                className="yn-input yn-input--mono"
                                placeholder="0-65535"
                                aria-invalid={!validDst}
                                value={draft.dstPortRaw}
                                onChange={e => updateField('dstPortRaw', e.target.value)}
                            />
                            {!validDst && <span role="alert">Enter ports from 0 to 65535 or ascending ranges, separated by commas.</span>}
                            <span className="yn-field__hint">e.g. <code>80</code>, <code>443</code>, <code>8080-8443</code>. {portHint}</span>
                        </div>
                    </div>
                    <div className="yn-field">
                        <label className="yn-field__label">
                            Protocol ranges
                            <div className="acl-field-label-actions">
                                <button
                                    type="button"
                                    className="yn-btn yn-btn--ghost yn-btn--sm acl-any-btn"
                                    onClick={() => updateField('protoRaw', '0-65535')}
                                    title="Set to full range (any protocol)"
                                >
                                    + any
                                </button>
                            </div>
                        </label>
                        <input
                            className="yn-input yn-input--mono"
                            placeholder="1536-1791"
                            value={draft.protoRaw}
                            onChange={e => updateField('protoRaw', e.target.value)}
                        />
                        <span className="yn-field__hint">
                            Encoded as <code>(ip_proto &lt;&lt; 8) | subtype</code>.
                            TCP=<code>1536-1791</code>, UDP=<code>4352-4607</code>, ICMP=<code>256-511</code>.{' '}
                            Empty = no match.
                        </span>
                        <div className="acl-proto-presets">
                            {[
                                { label: '+ TCP', range: '1536-1791' },
                                { label: '+ UDP', range: '4352-4607' },
                                { label: '+ ICMP', range: '256-511' },
                                { label: '+ ICMPv6', range: '14848-15103' },
                                { label: '+ GRE', range: '12032-12287' },
                                { label: '+ ESP', range: '12800-13055' },
                            ].map(({ label, range }) => (
                                <button
                                    key={range}
                                    type="button"
                                    className="yn-btn yn-btn--ghost acl-proto-preset"
                                    onClick={() => {
                                        const current = draft.protoRaw.trim();
                                        if (!current) {
                                            updateField('protoRaw', range);
                                        } else if (!current.includes(range)) {
                                            updateField('protoRaw', `${current}, ${range}`);
                                        }
                                    }}
                                >
                                    {label}
                                </button>
                            ))}
                        </div>
                    </div>
                </div>
            </section>}

            <section className="yn-section">
                <div className="yn-section-h">Match — L2 / device</div>
                <div className="yn-section__body">
                    <div className="yn-field">
                        <label className="yn-field__label">VLAN ranges</label>
                        <input
                            className="yn-input yn-input--mono"
                            placeholder="0-4095"
                            value={draft.vlanRaw}
                            onChange={e => updateField('vlanRaw', e.target.value)}
                        />
                        <span className="yn-field__hint">
                            Single <code>100</code>, range <code>100-200</code>, list <code>100, 200, 300-400</code>. Empty = no match. Use 0-4095 for all VLANs.
                        </span>
                    </div>
                    <div className="yn-field">
                        <label className="yn-field__label">
                            Devices
                            <span className="yn-field__count">{draft.deviceNames.length || 'any'}</span>
                        </label>
                        <ChipInput
                            ref={deviceNamesRef}
                            value={draft.deviceNames}
                            onChange={v => updateField('deviceNames', v)}
                            placeholder="eth0, 0000:81:00.0…"
                            kind="device"
                            wildcardLabel="Any device"
                            validator={isValidDeviceName}
                        />
                    </div>
                </div>
            </section>
        </DrawerShell>
    );
});

RuleDrawer.displayName = 'RuleDrawer';

export default RuleDrawer;
