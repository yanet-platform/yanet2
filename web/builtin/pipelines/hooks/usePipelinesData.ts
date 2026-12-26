import { useCallback } from 'react';
import { API, functionNames } from '@yanet/core/api';
import { toaster } from '@yanet/core/utils';
import type { Pipeline, PipelinesAction } from '../types';
import { pipelinesReducer, initialState } from '../reducer';
import { apiToLocal, localToApi } from '../wire';
import { useEditableEntityStore } from '../../_shared/editableEntityStore';

export interface UsePipelinesDataResult {
    pipelines: Pipeline[];
    loading: boolean;
    isDirty: (pipelineId: string) => boolean;
    getServerPipeline: (pipelineId: string) => Pipeline | null;
    dispatch: (action: PipelinesAction) => void;
    savePipeline: (pipelineId: string) => Promise<void>;
    discardPipeline: (pipelineId: string) => void;
    createPipeline: (name: string) => Promise<boolean>;
    deletePipeline: (pipelineId: string) => Promise<boolean>;
    loadFunctionList: () => Promise<string[]>;
}

/**
 * Loads all pipelines from the API, manages local edit state via useReducer,
 * and exposes per-pipeline save/discard/create operations.
 */
export const usePipelinesData = (): UsePipelinesDataResult => {
    const store = useEditableEntityStore({
        reducer: pipelinesReducer,
        initialState,
        api: {
            list: () => API.pipelines.list({}),
            get: name => API.pipelines.get({ id: { name } }),
            update: API.pipelines.update,
            delete: name => API.pipelines.delete({ id: { name } }),
        },
        getNames: resp => (resp.ids ?? []).map(id => id.name ?? ''),
        apiToLocal: resp => resp.pipeline && apiToLocal(resp.pipeline),
        localToApi: pl => ({ pipeline: localToApi(pl) }),
        makeCreateRequest: name => ({ pipeline: { id: { name }, functions: [] } }),
        toastPrefix: 'pl',
        entityLabel: 'Pipeline',
    });

    const getServerPipeline = useCallback(
        (pipelineId: string): Pipeline | null => store.getServer(pipelineId),
        [store.getServer],
    );

    const savePipeline = useCallback(
        (pipelineId: string): Promise<void> => store.save(pipelineId),
        [store.save],
    );

    const discardPipeline = useCallback(
        (pipelineId: string): void => store.discard(pipelineId),
        [store.discard],
    );

    const isDirty = useCallback(
        (pipelineId: string): boolean => store.isDirty(pipelineId),
        [store.isDirty],
    );

    const createPipeline = useCallback(
        (name: string): Promise<boolean> => store.create(name),
        [store.create],
    );

    const deletePipeline = useCallback(
        (pipelineId: string): Promise<boolean> => store.remove(pipelineId),
        [store.remove],
    );

    const loadFunctionList = useCallback(async (): Promise<string[]> => {
        try {
            return functionNames(await API.functions.list());
        } catch (err) {
            toaster.error('pl-fn-list', 'Failed to load function list', err);
            return [];
        }
    }, []);

    return {
        pipelines: store.entities,
        loading: store.loading,
        isDirty,
        getServerPipeline,
        dispatch: store.dispatch,
        savePipeline,
        discardPipeline,
        createPipeline,
        deletePipeline,
        loadFunctionList,
    };
};
