import {computed, type MaybeRefOrGetter, toValue} from 'vue'
import {mutationOptions, useMutation, useQuery} from '@tanstack/vue-query'

import {
	taskContinuationRuleDelete,
	taskContinuationRuleRead,
	taskContinuationRuleUpsert,
	taskContinuationRunRetry,
	taskContinuationRunsList,
} from '@/client/generated'
import type {ContinuationRuleBody, TaskContinuationRun} from '@/client/generated'
import {ApiError} from '@/client/problem'
import {queryClient} from '@/client/queryClient'

export const continuationKeys = {
	rule: (taskId: number) => ['task-continuation-rule', taskId] as const,
	runs: (taskId: number) => ['task-continuation-runs', taskId] as const,
}

export type ContinuationRuleInput = {
	successor_title: string
	due_offset_seconds: number
}

export function isContinuationNotFound(err: unknown): boolean {
	return err instanceof ApiError && err.status === 404
}

export function continuationRuleQueryOptions(taskId: number) {
	return {
		queryKey: continuationKeys.rule(taskId),
		queryFn: async (): Promise<ContinuationRuleBody | null> => {
			try {
				const {data} = await taskContinuationRuleRead({path: {task: taskId}})
				return data ?? null
			} catch (err) {
				// A missing rule is the normal "not configured" state, not an error.
				if (isContinuationNotFound(err)) {
					return null
				}
				throw err
			}
		},
		staleTime: 30_000,
	}
}

export function continuationRunsQueryOptions(taskId: number) {
	return {
		queryKey: continuationKeys.runs(taskId),
		queryFn: async (): Promise<TaskContinuationRun[]> => {
			const {data} = await taskContinuationRunsList({
				path: {task: taskId},
				query: {page: 1, per_page: 20},
			})
			return data?.items ?? []
		},
		staleTime: 15_000,
	}
}

export function useContinuationRuleQuery(taskId: MaybeRefOrGetter<number>) {
	return useQuery(computed(() => continuationRuleQueryOptions(toValue(taskId))))
}

export function useContinuationRunsQuery(taskId: MaybeRefOrGetter<number>) {
	return useQuery(computed(() => continuationRunsQueryOptions(toValue(taskId))))
}

export function upsertContinuationRuleMutationOptions() {
	return mutationOptions({
		mutationFn: async ({taskId, ...body}: {taskId: number} & ContinuationRuleInput) => {
			const {data} = await taskContinuationRuleUpsert({
				path: {task: taskId},
				body,
			})
			return data
		},
		onSuccess: (_data, vars) => {
			void queryClient.invalidateQueries({queryKey: continuationKeys.rule(vars.taskId)})
			void queryClient.invalidateQueries({queryKey: continuationKeys.runs(vars.taskId)})
		},
	})
}

export function useUpsertContinuationRuleMutation() {
	return useMutation(upsertContinuationRuleMutationOptions())
}

export function deleteContinuationRuleMutationOptions() {
	return mutationOptions({
		mutationFn: async (taskId: number) => {
			await taskContinuationRuleDelete({path: {task: taskId}})
		},
		onSuccess: (_data, taskId) => {
			void queryClient.setQueryData(continuationKeys.rule(taskId), null)
			void queryClient.invalidateQueries({queryKey: continuationKeys.runs(taskId)})
		},
	})
}

export function useDeleteContinuationRuleMutation() {
	return useMutation(deleteContinuationRuleMutationOptions())
}

export function retryContinuationRunMutationOptions() {
	return mutationOptions({
		mutationFn: async (runId: number) => {
			const {data} = await taskContinuationRunRetry({path: {run: runId}})
			return data
		},
		onSuccess: (run) => {
			if (run?.source_task_id) {
				void queryClient.invalidateQueries({queryKey: continuationKeys.runs(run.source_task_id)})
			}
		},
	})
}

export function useRetryContinuationRunMutation() {
	return useMutation(retryContinuationRunMutationOptions())
}
