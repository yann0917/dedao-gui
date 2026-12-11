<template>
    <el-dialog
        v-model="dialogVisible"
        :title="isCourse ? '发送整门课程到 ima' : '发送到 ima'"
        align-center
        width="480px"
        :before-close="closeDialog"
        class="custom-ima-dialog"
    >
        <div v-if="statusLoaded && !status?.configured" class="ima-setup-tip">
            <el-alert type="warning" :closable="false" show-icon>
                <template #title>尚未配置 ima 凭证</template>
                请先在 设置 中填写 ima Client ID 和 API Key，
                <el-link type="primary" :underline="false" @click="gotoSetting">前往设置</el-link>
            </el-alert>
        </div>

        <div v-else class="ima-send-container">
            <div v-if="batchState.active || batchState.finished" class="batch-progress">
                <div class="batch-header">
                    <span class="batch-title">{{ batchState.title }}</span>
                    <span class="batch-count">{{ batchState.current }}/{{ batchState.total }}</span>
                </div>
                <el-progress
                    :percentage="batchState.percentage"
                    :status="batchState.failed > 0 && batchState.percentage === 100 ? 'warning' : undefined"
                />
                <div class="batch-logs" ref="logContainer">
                    <div
                        v-for="(log, index) in batchState.logs"
                        :key="index"
                        class="batch-log"
                        :class="'level-' + log.level"
                    >{{ log.message }}</div>
                </div>
            </div>

            <template v-else>
                <div class="send-target">
                    <div class="section-label">发送「{{ title }}」到</div>
                    <el-radio-group v-model="target">
                        <el-radio-button label="note">笔记</el-radio-button>
                        <el-radio-button label="kb">知识库</el-radio-button>
                    </el-radio-group>
                </div>

                <div v-if="target === 'kb'" class="target-detail">
                    <el-select
                        v-model="knowledgeBaseId"
                        filterable
                        placeholder="选择知识库（ima 暂不支持接口创建，请先在 ima 客户端创建）"
                        :loading="loadingKB"
                        style="width: 100%"
                    >
                        <el-option
                            v-for="kb in knowledgeBases"
                            :key="kb.id"
                            :label="kb.name"
                            :value="kb.id"
                        />
                    </el-select>
                    <el-checkbox v-model="allowDuplicate">同名时保留副本（文件名追加时间戳）</el-checkbox>
                </div>

                <div v-else class="target-detail">
                    <el-select
                        v-model="notebookName"
                        filterable
                        allow-create
                        default-first-option
                        clearable
                        placeholder="不归档，保存为普通笔记"
                        :loading="loadingNB"
                        style="width: 100%"
                    >
                        <el-option
                            v-for="nb in notebooks"
                            :key="nb.id"
                            :label="`${nb.name}（${nb.noteNumber} 篇）`"
                            :value="nb.name"
                        />
                    </el-select>
                    <div class="form-tip">选择或输入笔记本名称，不存在时自动创建</div>
                </div>

                <el-checkbox v-model="resend">忽略同步记录（已发送过的文稿也重新发送）</el-checkbox>
            </template>
        </div>

        <template #footer>
            <div class="dialog-footer">
                <el-button @click="closeDialog">{{ batchState.active ? '后台运行' : '取消' }}</el-button>
                <el-button
                    v-if="!batchState.finished"
                    type="primary"
                    @click="send()"
                    :loading="sending"
                    :disabled="!canSend || batchState.active"
                >{{ isCourse ? '开始发送' : '发送' }}</el-button>
                <el-button v-else type="primary" @click="closeDialog">完成</el-button>
            </div>
        </template>
    </el-dialog>
</template>

<script lang="ts" setup>
import { computed, nextTick, onMounted, onUnmounted, ref } from 'vue'
import { ElMessage } from 'element-plus'
import { Events } from '@wailsio/runtime'
import { ImaStatus, ImaKnowledgeBases, ImaNotebooks, SendToIma } from '@backend-bindings/app'
import { useAppRouter } from '../composables/useRouter'

const { pushSetting } = useAppRouter()

const props = defineProps({
    dialogVisible: {
        type: Boolean,
        default: false,
    },
    // article-课程文稿单篇 / course-整门课程 / odob-听书文稿单篇
    mode: {
        type: String,
        default: 'article',
    },
    enid: {
        type: String,
        default: '',
    },
    title: {
        type: String,
        default: '',
    },
})
const emits = defineEmits(['close'])

const isCourse = computed(() => props.mode === 'course')
const aType = computed(() => (props.mode === 'odob' ? 2 : 1))

const dialogVisible = ref(false)
const statusLoaded = ref(false)
const status = ref<any>(null)

const target = ref('note')
const knowledgeBaseId = ref('')
const knowledgeBases = ref<any[]>([])
const loadingKB = ref(false)
const notebookName = ref('')
const notebooks = ref<any[]>([])
const loadingNB = ref(false)
const allowDuplicate = ref(false)
const resend = ref(false)
const sending = ref(false)

const batchState = ref({
    active: false,
    finished: false,
    title: '',
    current: 0,
    total: 0,
    percentage: 0,
    failed: 0,
    logs: [] as { level: string; message: string }[],
})
const logContainer = ref<HTMLElement>()

const canSend = computed(() => {
    if (target.value === 'kb') return knowledgeBaseId.value !== ''
    return true
})

onMounted(() => {
    dialogVisible.value = props.dialogVisible
    loadStatus()
    Events.On('ima:send:update', onSendEvent as any)
})

onUnmounted(() => {
    Events.Off('ima:send:update')
})

const loadStatus = async () => {
    try {
        status.value = await ImaStatus()
    } catch (error) {
        status.value = { configured: false }
    }
    statusLoaded.value = true

    // 凭证可用时预取目标列表
    if (status.value?.configured) {
        loadKnowledgeBases()
        loadNotebooks()
    }
}

const loadKnowledgeBases = async () => {
    loadingKB.value = true
    try {
        knowledgeBases.value = (await ImaKnowledgeBases()) ?? []
    } catch (error) {
        ElMessage({ message: `获取知识库列表失败：${error}`, type: 'warning' })
    } finally {
        loadingKB.value = false
    }
}

const loadNotebooks = async () => {
    loadingNB.value = true
    try {
        notebooks.value = (await ImaNotebooks()) ?? []
    } catch (error) {
        ElMessage({ message: `获取笔记本列表失败：${error}`, type: 'warning' })
    } finally {
        loadingNB.value = false
    }
}

const gotoSetting = () => {
    closeDialog()
    pushSetting()
}

const onSendEvent = (payload: any) => {
    const data = payload?.data ?? payload
    if (String(data?.courseEnid ?? '') !== props.enid) return

    const type = String(data?.type ?? '')
    if (type === 'log') {
        batchState.value.logs.push({ level: String(data?.level ?? 'info'), message: String(data?.message ?? '') })
        if (batchState.value.logs.length > 200) {
            batchState.value.logs.splice(0, batchState.value.logs.length - 200)
        }
        nextTick(() => {
            if (logContainer.value) logContainer.value.scrollTop = logContainer.value.scrollHeight
        })
        return
    }
    if (typeof data?.current === 'number') batchState.value.current = data.current
    if (typeof data?.total === 'number' && data.total > 0) batchState.value.total = data.total
    if (type === 'progress') {
        batchState.value.percentage = typeof data?.progress === 'number' ? data.progress : batchState.value.percentage
        return
    }
    if (type === 'done') {
        batchState.value.active = false
        batchState.value.finished = true
        batchState.value.percentage = 100
        batchState.value.logs.push({ level: 'info', message: String(data?.message ?? '') })
        return
    }
    if (type === 'error') {
        batchState.value.active = false
        batchState.value.finished = true
        batchState.value.failed = batchState.value.failed || 1
        batchState.value.logs.push({ level: 'error', message: String(data?.message ?? '') })
    }
}

const closeDialog = () => {
    dialogVisible.value = false
    emits('close')
}

const send = async () => {
    sending.value = true
    try {
        const resp: any = await SendToIma({
            target: target.value,
            knowledgeBaseId: knowledgeBaseId.value,
            knowledgeBaseName: knowledgeBases.value.find((kb) => kb.id === knowledgeBaseId.value)?.name ?? '',
            allowDuplicate: allowDuplicate.value,
            resend: resend.value,
            notebookName: notebookName.value,
            aType: aType.value,
            enid: isCourse.value ? '' : props.enid,
            courseEnid: isCourse.value ? props.enid : '',
            title: props.title,
        })

        if (resp?.batch) {
            batchState.value = {
                active: true,
                finished: false,
                title: props.title,
                current: 0,
                total: resp.total ?? 0,
                percentage: 0,
                failed: 0,
                logs: [],
            }
            ElMessage({ message: `已开始发送 ${resp.total} 篇文稿`, type: 'success' })
            return
        }

        // 单篇同步完成
        const destLabel = target.value === 'kb' ? '知识库' : '笔记'
        const refLabel = target.value === 'kb' && resp?.fileName ? resp.fileName : (resp?.title ?? '')
        ElMessage({ message: `已发送到 ima ${destLabel}：${refLabel}`, type: 'success' })
        closeDialog()
    } catch (error) {
        ElMessage({ message: String(error), type: 'warning' })
    } finally {
        sending.value = false
    }
}
</script>

<style scoped>
.ima-setup-tip {
    padding: 8px 4px;
}

.ima-send-container {
    display: flex;
    flex-direction: column;
    gap: 16px;
    padding: 4px 8px;
}

.section-label {
    font-size: 14px;
    color: var(--text-secondary);
    margin-bottom: 12px;
    font-weight: 500;
}

.target-detail {
    display: flex;
    flex-direction: column;
    gap: 12px;
}

.form-tip {
    color: var(--text-tertiary);
    font-size: 12px;
}

.batch-progress {
    display: flex;
    flex-direction: column;
    gap: 12px;
}

.batch-header {
    display: flex;
    justify-content: space-between;
    align-items: center;
}

.batch-title {
    font-size: 14px;
    font-weight: 500;
    color: var(--text-primary);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
}

.batch-count {
    font-size: 13px;
    color: var(--text-secondary);
    flex-shrink: 0;
}

.batch-logs {
    max-height: 220px;
    overflow-y: auto;
    background: var(--fill-color-light, #fafafa);
    border: 1px solid var(--border-color-lighter, #ebeef5);
    border-radius: 4px;
    padding: 10px 12px;
    font-size: 12px;
    line-height: 1.8;
}

.batch-log {
    word-break: break-all;
    color: var(--text-regular, #606266);
}

.batch-log.level-warning {
    color: #e6a23c;
}

.batch-log.level-error {
    color: #f56c6c;
}

.dialog-footer {
    display: flex;
    justify-content: center;
    gap: 16px;
    padding-bottom: 8px;
}
</style>
