import { useCallback, useEffect, useMemo, useReducer, useRef, useState } from 'react';
import { toaster } from '@yanet/core/utils';
import type { EntityState, BaseEntityAction } from './reducer';

/** API surface required by the generic store. */
export interface EntityStoreApi<L, G, U> {
    /** List all entity ids. */
    list: () => Promise<L>;
    /** Fetch a single entity by id. */
    get: (name: string) => Promise<G>;
    /** Create or update an entity. */
    update: (request: U) => Promise<unknown>;
    /** Delete an entity by id. */
    delete: (name: string) => Promise<unknown>;
}

/** Configuration passed to useEditableEntityStore. */
export interface EditableEntityStoreConfig<T, L, G, U, A> {
    /** Reducer that handles both module-specific actions and base entity actions. */
    reducer: (state: EntityState<T>, action: A | BaseEntityAction<T>) => EntityState<T>;
    /** Initial state value. */
    initialState: EntityState<T>;
    /** API module for CRUD operations. */
    api: EntityStoreApi<L, G, U>;
    /** Entity names in the order returned by the service. */
    getNames: (response: L) => string[];
    /** A missing entity leaves the local copy unchanged. */
    apiToLocal: (response: G) => T | undefined;
    localToApi: (local: T) => U;
    makeCreateRequest: (name: string) => U;
    /** Toast key prefix (e.g. "fn-ng" or "pl"). */
    toastPrefix: string;
    /** Human-readable entity label (e.g. "Function" or "Pipeline"). */
    entityLabel: string;
}

/** Public surface returned by useEditableEntityStore. */
export interface EditableEntityStoreResult<T, A> {
    entities: T[];
    loading: boolean;
    isDirty: (id: string) => boolean;
    getServer: (id: string) => T | null;
    dispatch: (action: A) => void;
    save: (id: string) => Promise<void>;
    discard: (id: string) => void;
    create: (name: string) => Promise<boolean>;
    remove: (id: string) => Promise<boolean>;
    reload: () => Promise<void>;
}

/**
 * Generic hook for editable entity stores (functions, pipelines).
 * Manages list-load, parallel-get, and CRUD operations, delegating
 * state shape to the provided reducer.
 */
export const useEditableEntityStore = <T, L, G, U, A>(
    config: EditableEntityStoreConfig<T, L, G, U, A>,
): EditableEntityStoreResult<T, A> => {
    const configRef = useRef(config);
    configRef.current = config;

    const { reducer, initialState } = config;

    const [state, rawDispatch] = useReducer(
        reducer as (state: EntityState<T>, action: A | BaseEntityAction<T>) => EntityState<T>,
        initialState,
    );
    const stateRef = useRef(state);
    stateRef.current = state;

    const [loading, setLoading] = useState(true);
    const [entityIds, setEntityIds] = useState<string[]>([]);

    const dispatch = useCallback((action: A) => {
        rawDispatch(action);
    }, []);

    const load = useCallback(async (): Promise<void> => {
        const { api, getNames, apiToLocal, toastPrefix, entityLabel } = configRef.current;
        setLoading(true);
        try {
            const names = getNames(await api.list()).filter(Boolean);
            setEntityIds(names);

            await Promise.all(names.map(async (id) => {
                try {
                    const entity = apiToLocal(await api.get(id));
                    if (entity !== undefined) {
                        rawDispatch({ type: 'LOAD_ENTITY', entity, id } as BaseEntityAction<T>);
                    }
                } catch (err) {
                    toaster.error(
                        `${toastPrefix}-load`,
                        `Failed to load ${entityLabel.toLowerCase()} ${id}`,
                        err,
                    );
                }
            }));
        } catch (err) {
            toaster.error(`${toastPrefix}-list`, `Failed to load ${entityLabel.toLowerCase()}s`, err);
        } finally {
            setLoading(false);
        }
    }, []);

    useEffect(() => {
        load();
    }, [load]);

    const save = useCallback(async (id: string): Promise<void> => {
        const { api, localToApi, apiToLocal, toastPrefix, entityLabel } = configRef.current;
        const entity = stateRef.current.local[id];
        if (!entity) {
            return;
        }
        try {
            await api.update(localToApi(entity));
            // Fetch the server-authoritative state after save so LOAD_ENTITY
            // reflects any normalisation the backend may have applied.
            let serverEntity: T | undefined;
            try {
                serverEntity = apiToLocal(await api.get(id));
            } catch {
                // Fall back to the local entity so save still clears dirty.
            }
            const committed = serverEntity ?? entity;
            rawDispatch({ type: 'LOAD_ENTITY', entity: committed, id } as BaseEntityAction<T>);
            toaster.success(`${toastPrefix}-save-${id}`, `${entityLabel} "${id}" saved.`);
        } catch (err) {
            toaster.error(
                `${toastPrefix}-save-err-${id}`,
                `Failed to save "${id}"`,
                err,
            );
        }
    }, []);

    const discard = useCallback((id: string): void => {
        const server = stateRef.current.server[id];
        if (server) {
            rawDispatch({ type: 'LOAD_ENTITY', entity: server, id } as BaseEntityAction<T>);
        }
    }, []);

    const isDirty = useCallback((id: string): boolean => state.dirty.has(id), [state.dirty]);

    const getServer = useCallback((id: string): T | null =>
        state.server[id] ?? null, [state.server]);

    const create = useCallback(async (name: string): Promise<boolean> => {
        const { api, makeCreateRequest, toastPrefix, entityLabel } = configRef.current;
        try {
            await api.update(makeCreateRequest(name));
            await load();
            toaster.success(`${toastPrefix}-create-${name}`, `${entityLabel} "${name}" created.`);
            return true;
        } catch (err) {
            toaster.error(
                `${toastPrefix}-create-err-${name}`,
                `Failed to create "${name}"`,
                err,
            );
            return false;
        }
    }, [load]);

    const remove = useCallback(async (id: string): Promise<boolean> => {
        const { api, toastPrefix, entityLabel } = configRef.current;
        try {
            await api.delete(id);
            rawDispatch({ type: 'REMOVE_ENTITY', id } as BaseEntityAction<T>);
            setEntityIds(prev => prev.filter(eid => eid !== id));
            toaster.success(`${toastPrefix}-delete-${id}`, `${entityLabel} "${id}" deleted.`);
            return true;
        } catch (err) {
            toaster.error(
                `${toastPrefix}-delete-err-${id}`,
                `Failed to delete "${id}"`,
                err,
            );
            return false;
        }
    }, []);

    const entities = useMemo(
        () => entityIds.map(id => state.local[id]).filter((e): e is T => e !== undefined),
        [entityIds, state.local],
    );

    return { entities, loading, isDirty, getServer, dispatch, save, discard, create, remove, reload: load };
};
