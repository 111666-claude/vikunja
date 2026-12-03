<template>
	<div class="continuation-rule">
		<h3 class="continuation-heading">
			<Icon
				icon="link"
				class="continuation-heading-icon"
			/>
			{{ $t('task.continuation.label') }}
		</h3>

		<div
			v-if="isLoading"
			class="continuation-muted"
		>
			<span class="loading-dot" />
		</div>

		<template v-else>
			<!-- Existing rule: summary with edit/remove -->
			<div
				v-if="rule && !editing"
				class="continuation-summary"
			>
				<p class="continuation-line">
					<Icon
						icon="arrow-right"
						class="continuation-icon"
					/>
					<span class="continuation-title">{{ rule.successor_title }}</span>
				</p>
				<p class="continuation-muted">
					{{ offsetSummary(rule.due_offset_seconds ?? 0, rule.successor_title ?? '') }}
				</p>
				<div
					v-if="canWrite"
					class="continuation-actions"
				>
					<XButton
						variant="secondary"
						class="is-small"
						@click="startEdit"
					>
						{{ $t('task.continuation.edit') }}
					</XButton>
					<XButton
						variant="secondary"
						danger
						class="is-small"
						:loading="deletePending"
						@click="onDelete"
					>
						{{ confirmingDelete ? $t('task.continuation.remove') + '?' : $t('task.continuation.remove') }}
					</XButton>
				</div>
			</div>

			<!-- Create / edit form (writers only; editing is only reachable for writers) -->
			<form
				v-if="canWrite && (!rule || editing)"
				class="continuation-form"
				@submit.prevent="onSave"
			>
				<p
					v-if="!rule"
					class="continuation-hint"
				>
					{{ $t('task.continuation.hint') }}
				</p>

				<label
					for="continuation-successor-title"
					class="continuation-label"
				>
					{{ $t('task.continuation.successorTitle') }}
				</label>
				<input
					id="continuation-successor-title"
					v-model="form.title"
					class="input"
					type="text"
					maxlength="1000"
					:placeholder="$t('task.continuation.successorTitlePlaceholder')"
				>

				<label
					for="continuation-offset-amount"
					class="continuation-label"
				>
					{{ $t('task.continuation.dueAfter') }}
				</label>
				<div class="field has-addons">
					<div class="control">
						<input
							id="continuation-offset-amount"
							v-model.number="form.amount"
							class="input"
							type="number"
							min="0"
							step="any"
						>
					</div>
					<div class="control">
						<div class="select">
							<select v-model="form.unit">
								<option value="hours">
									{{ $t('task.continuation.hours') }}
								</option>
								<option value="days">
									{{ $t('task.continuation.days') }}
								</option>
							</select>
						</div>
					</div>
				</div>

				<div class="button-group mbs-2">
					<XButton
						variant="secondary"
						class="is-small"
						@click="setQuick(3, 'days')"
					>
						{{ $t('task.continuation.threeDays') }}
					</XButton>
				</div>

				<div class="continuation-actions">
					<XButton
						type="submit"
						variant="primary"
						class="is-small"
						:loading="savePending"
					>
						{{ $t('task.continuation.save') }}
					</XButton>
					<XButton
						v-if="rule"
						variant="secondary"
						class="is-small"
						@click="cancelEdit"
					>
						{{ $t('task.continuation.cancel') }}
					</XButton>
				</div>
			</form>

			<p
				v-else-if="!rule"
				class="continuation-muted"
			>
				{{ $t('task.continuation.noRuleReadonly') }}
			</p>

			<!-- Execution ledger / retries -->
			<div
				v-if="runs.length > 0"
				class="continuation-runs"
			>
				<p class="continuation-runs-title">
					{{ $t('task.continuation.runs') }}
				</p>
				<ul>
					<li
						v-for="run in runs.slice(0, 5)"
						:key="run.id"
						class="continuation-run"
					>
						<span
							class="continuation-status"
							:class="`is-${run.status}`"
						>
							{{ statusLabel(run.status) }}
						</span>
						<span class="continuation-time">{{ formatTime(run.created) }}</span>
						<RouterLink
							v-if="run.successor_task_id"
							:to="taskLink(run.successor_task_id)"
							class="continuation-link"
						>
							{{ $t('task.continuation.viewSuccessor') }}
						</RouterLink>
						<XButton
							v-if="run.status === 'failed' && canWrite"
							variant="secondary"
							class="is-small"
							:loading="retryPending(run.id)"
							@click="onRetry(run.id)"
						>
							{{ $t('task.continuation.retry') }}
						</XButton>
						<span
							v-if="run.status === 'failed' && run.last_error"
							class="continuation-error"
							:title="run.last_error"
						>
							{{ run.last_error }}
						</span>
					</li>
				</ul>
			</div>
		</template>
	</div>
</template>

<script setup lang="ts">
import {computed, reactive, ref, watch} from 'vue'
import {useI18n} from 'vue-i18n'
import {useRouter} from 'vue-router'

import {error, success} from '@/message'
import {ApiError} from '@/client/problem'
import type {TaskContinuationRun} from '@/client/generated'
import {
	useContinuationRuleQuery,
	useContinuationRunsQuery,
	useDeleteContinuationRuleMutation,
	useRetryContinuationRunMutation,
	useUpsertContinuationRuleMutation,
} from '@/client/queries/taskContinuation'

const props = withDefaults(defineProps<{
	taskId: number
	canWrite?: boolean
}>(), {
	canWrite: false,
})

const {t} = useI18n({useScope: 'global'})
const router = useRouter()

const ruleQuery = useContinuationRuleQuery(() => props.taskId)
const runsQuery = useContinuationRunsQuery(() => props.taskId)
const upsertMutation = useUpsertContinuationRuleMutation()
const deleteMutation = useDeleteContinuationRuleMutation()
const retryMutation = useRetryContinuationRunMutation()

const rule = computed(() => ruleQuery.data.value ?? null)
const isLoading = computed(() => ruleQuery.isLoading.value)
const runs = computed<TaskContinuationRun[]>(() => runsQuery.data.value ?? [])

const savePending = computed(() => upsertMutation.isPending.value)
const deletePending = computed(() => deleteMutation.isPending.value)
const retryPendingId = ref<number | null>(null)
const retryPending = (runId?: number): boolean =>
	retryMutation.isPending.value && retryPendingId.value === runId

const editing = ref(false)
const confirmingDelete = ref(false)
const confirmTimer = ref<ReturnType<typeof setTimeout> | null>(null)

const form = reactive({
	title: '',
	amount: 3,
	unit: 'days' as 'hours' | 'days',
})

function fillFormFromRule() {
	const current = rule.value
	form.title = current?.successor_title ?? ''
	const offset = current?.due_offset_seconds ?? 3 * 24 * 3600
	if (offset > 0 && offset % (24 * 3600) === 0) {
		form.amount = offset / (24 * 3600)
		form.unit = 'days'
	} else if (offset > 0 && offset % 3600 === 0) {
		form.amount = offset / 3600
		form.unit = 'hours'
	} else {
		form.amount = offset / 3600
		form.unit = 'hours'
	}
}

watch(rule, (current) => {
	if (current && !editing.value) {
		fillFormFromRule()
	}
}, {immediate: true})

function startEdit() {
	fillFormFromRule()
	editing.value = true
	confirmingDelete.value = false
}

function cancelEdit() {
	editing.value = false
}

function setQuick(amount: number, unit: 'hours' | 'days') {
	form.amount = amount
	form.unit = unit
}

function currentOffsetSeconds(): number {
	const amount = Number(form.amount)
	if (!Number.isFinite(amount) || amount < 0) {
		return -1
	}
	return Math.round(amount * (form.unit === 'days' ? 24 * 3600 : 3600))
}

function errorMessage(err: unknown): string {
	return err instanceof ApiError ? err.message : String(err)
}

async function onSave() {
	if (!form.title.trim()) {
		error({message: t('task.continuation.invalidTitle')})
		return
	}
	const offset = currentOffsetSeconds()
	if (offset < 0) {
		error({message: t('task.continuation.invalidOffset')})
		return
	}
	try {
		await upsertMutation.mutateAsync({
			taskId: props.taskId,
			successor_title: form.title.trim(),
			due_offset_seconds: offset,
		})
		editing.value = false
		success({message: t('task.continuation.saved')})
	} catch (err) {
		error({message: errorMessage(err)})
	}
}

async function onDelete() {
	if (!confirmingDelete.value) {
		confirmingDelete.value = true
		if (confirmTimer.value) {
			clearTimeout(confirmTimer.value)
		}
		confirmTimer.value = setTimeout(() => {
			confirmingDelete.value = false
		}, 4000)
		return
	}
	try {
		await deleteMutation.mutateAsync(props.taskId)
		confirmingDelete.value = false
		editing.value = false
		success({message: t('task.continuation.deleted')})
	} catch (err) {
		error({message: errorMessage(err)})
	}
}

async function onRetry(runId?: number) {
	if (!runId) {
		return
	}
	retryPendingId.value = runId
	try {
		await retryMutation.mutateAsync(runId)
		success({message: t('task.continuation.retrySuccess')})
		await runsQuery.refetch()
	} catch (err) {
		error({message: errorMessage(err)})
	} finally {
		retryPendingId.value = null
	}
}

function statusLabel(status?: string): string {
	switch (status) {
		case 'pending':
			return t('task.continuation.statusPending')
		case 'running':
			return t('task.continuation.statusRunning')
		case 'succeeded':
			return t('task.continuation.statusSucceeded')
		case 'failed':
			return t('task.continuation.statusFailed')
		case 'canceled':
			return t('task.continuation.statusCanceled')
		default:
			return status ?? ''
	}
}

function offsetSummary(seconds: number, title: string): string {
	const unitDays = t('task.continuation.days')
	const unitHours = t('task.continuation.hours')
	if (seconds % (24 * 3600) === 0) {
		return t('task.continuation.configuredSummary', {
			title,
			amount: seconds / (24 * 3600),
			unit: unitDays,
		})
	}
	if (seconds % 3600 === 0) {
		return t('task.continuation.configuredSummary', {
			title,
			amount: seconds / 3600,
			unit: unitHours,
		})
	}
	return t('task.continuation.configuredSummary', {title, amount: seconds, unit: 's'})
}

function formatTime(iso?: string): string {
	if (!iso) {
		return ''
	}
	const date = new Date(iso)
	return Number.isNaN(date.getTime()) ? iso : date.toLocaleString()
}

function taskLink(taskId: number): string {
	return router.resolve({name: 'task.detail', params: {id: String(taskId)}}).fullPath
}
</script>

<style lang="scss" scoped>
.continuation-rule {
	display: flex;
	flex-direction: column;
	gap: .5rem;
	min-inline-size: 0;
	padding-block: .375rem;
	border-block-end: 1px solid var(--grey-200);
}

.continuation-heading {
	display: flex;
	align-items: center;
	gap: .5rem;
	margin: 0;
	min-block-size: 2rem;
	color: var(--grey-600);
	font-size: .875rem;
	font-weight: 500;
}

.continuation-heading-icon {
	inline-size: .875rem;
	color: var(--grey-400);
	flex-shrink: 0;
}

.continuation-muted {
	color: var(--grey-600);
	font-size: .8125rem;
	margin: 0;
}

.continuation-hint {
	color: var(--grey-600);
	font-size: .8125rem;
	margin: 0 0 .25rem;
}

.continuation-label {
	display: block;
	font-size: .8125rem;
	font-weight: 600;
	margin-block-end: .25rem;
	color: var(--grey-700);
}

.continuation-line {
	display: flex;
	align-items: center;
	gap: .4rem;
	margin: 0;
	font-weight: 600;
}

.continuation-icon {
	color: var(--primary);
	inline-size: .875rem;
	flex-shrink: 0;
}

.continuation-title {
	overflow: hidden;
	text-overflow: ellipsis;
	white-space: nowrap;
}

.continuation-actions {
	display: flex;
	flex-wrap: wrap;
	gap: .4rem;
	margin-block-start: .25rem;
}

.button-group {
	display: flex;
	flex-wrap: wrap;
	gap: .25rem;
}

.continuation-runs {
	border-block-start: 1px solid var(--grey-200);
	padding-block-start: .5rem;
}

.continuation-runs-title {
	font-size: .75rem;
	font-weight: 700;
	text-transform: uppercase;
	letter-spacing: .04em;
	color: var(--grey-500);
	margin: 0 0 .375rem;
}

.continuation-run {
	display: flex;
	flex-wrap: wrap;
	align-items: center;
	gap: .375rem .5rem;
	font-size: .75rem;
	padding-block: .25rem;
}

.continuation-status {
	display: inline-flex;
	align-items: center;
	padding: .05rem .4rem;
	border-radius: 999px;
	font-weight: 600;
	background: var(--grey-200);
	color: var(--grey-700);

	&.is-succeeded {
		background: var(--success-light, #e6f4ea);
		color: var(--success, #1e7e34);
	}

	&.is-failed {
		background: var(--danger-light, #fde8e8);
		color: var(--danger, #c0392b);
	}

	&.is-running,
	&.is-pending {
		background: var(--warning-light, #fff4e0);
		color: var(--warning, #9a6700);
	}

	&.is-canceled {
		opacity: .7;
	}
}

.continuation-time {
	color: var(--grey-500);
}

.continuation-link {
	color: var(--primary);
	font-weight: 600;
	text-decoration: none;

	&:hover {
		text-decoration: underline;
	}
}

.continuation-error {
	flex-basis: 100%;
	color: var(--danger);
	overflow: hidden;
	text-overflow: ellipsis;
	white-space: nowrap;
}

.loading-dot {
	display: inline-block;
	inline-size: 1rem;
	block-size: 1rem;
	border-radius: 50%;
	border: 2px solid var(--grey-300);
	border-block-start-color: var(--primary);
	animation: continuation-spin .8s linear infinite;
}

@keyframes continuation-spin {
	to {
		transform: rotate(360deg);
	}
}
</style>
