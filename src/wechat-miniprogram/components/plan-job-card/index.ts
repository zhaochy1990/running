import { PLAN_JOB_PHASES, phaseIndexForStage, phaseStates, planJobTrack, type PlanJobPhaseState } from '../../utils/planJobProgress';
import type { CoachCardMetric } from '../../utils/coachCards';
import type { PlanJobCardView } from '../../utils/planJobCards';

const TICK_MS = 120;

interface PhaseRow {
  key: string;
  label: string;
  state: PlanJobPhaseState;
}

interface JobCardData {
  status: PlanJobCardView['status'];
  stepIndex: number;
  totalSteps: number;
  percent: number;
  holding: boolean;
  phaseRows: PhaseRow[];
  title: string;
  subtitle: string;
  badge: string;
  statusTone: 'accent' | 'success' | 'warning';
  metrics: CoachCardMetric[];
  primaryText: string;
  secondaryText: string;
  applied: boolean;
  paused: boolean;
}

type JobCardProps = {
  job: { type: ObjectConstructor; value: PlanJobCardView | null };
};

interface JobCardInstance {
  _timer: number | null;
}

type JobCardMethods = {
  restartTicker(): void;
  stopTicker(): void;
  tick(): void;
  syncFromJob(): void;
  onPrimaryTap(): void;
  onSecondaryTap(): void;
  onResumeTap(): void;
};

function phaseRows(phaseIndex: number, finished: boolean): PhaseRow[] {
  const states = phaseStates(phaseIndex, finished);
  return PLAN_JOB_PHASES.map((phase, index) => ({ key: phase.key, label: phase.label, state: states[index] }));
}

Component<JobCardData, JobCardProps, JobCardMethods, [], JobCardInstance>({
  properties: {
    job: { type: Object, value: null },
  },

  data: {
    status: 'running',
    stepIndex: 1,
    totalSteps: PLAN_JOB_PHASES.length,
    percent: 0,
    holding: false,
    phaseRows: phaseRows(0, false),
    title: '',
    subtitle: '',
    badge: '',
    statusTone: 'accent',
    metrics: [],
    primaryText: '',
    secondaryText: '',
    applied: false,
    paused: false,
  },

  observers: {
    job() {
      this.restartTicker();
    },
  },

  lifetimes: {
    attached() {
      this.restartTicker();
    },
    detached() {
      this.stopTicker();
    },
  },

  pageLifetimes: {
    hide() {
      this.stopTicker();
    },
    show() {
      this.restartTicker();
    },
  },

  methods: {
    restartTicker() {
      this.stopTicker();
      this.syncFromJob();
      if ((this.properties.job as PlanJobCardView | null)?.status !== 'running') return;
      this._timer = setInterval(() => this.tick(), TICK_MS) as unknown as number;
    },

    stopTicker() {
      if (this._timer != null) {
        clearInterval(this._timer);
        this._timer = null;
      }
    },

    tick() {
      const job = this.properties.job as PlanJobCardView | null;
      if (!job || job.status !== 'running') {
        this.stopTicker();
        return;
      }
      const track = planJobTrack({
        elapsedMs: Date.now() - job.createdAt,
        targetPct: job.progressPct,
        targetPhase: phaseIndexForStage(job.stage, job.progressPct),
      });
      const percent = Math.round(track.percent);
      const stepIndex = track.phaseIndex + 1;
      if (percent === this.data.percent && stepIndex === this.data.stepIndex && track.holding === this.data.holding) return;
      this.setData({
        percent,
        stepIndex,
        badge: `第 ${stepIndex} 步 · 共 ${PLAN_JOB_PHASES.length} 步`,
        holding: track.holding,
        phaseRows: phaseRows(track.phaseIndex, false),
      });
    },

    syncFromJob() {
      const job = this.properties.job as PlanJobCardView | null;
      if (!job) return;
      const metrics = Array.isArray(job.metrics) ? job.metrics : [];
      if (job.status === 'done') {
        this.stopTicker();
        const applied = job.applied === true;
        this.setData({
          status: 'done',
          percent: 100,
          holding: false,
          phaseRows: phaseRows(0, true),
          badge: applied ? '已启用' : '训练计划已生成',
          statusTone: applied ? 'success' : 'accent',
          title: job.title ?? '训练计划已生成',
          subtitle: job.subtitle ?? '',
          metrics,
          primaryText: '查看完整计划',
          secondaryText: '修改目标',
          applied,
          paused: false,
        });
        return;
      }
      if (job.status === 'failed') {
        this.stopTicker();
        this.setData({
          status: 'failed',
          holding: false,
          badge: '未完成',
          statusTone: 'warning',
          title: '生成未能完成 · 请求已保留',
          subtitle: job.subtitle || '可以点重试重新提交，同一请求不会重复生成。',
          metrics,
          primaryText: job.subtitle ? '' : '重试',
          secondaryText: '修改目标',
          applied: false,
          paused: false,
        });
        return;
      }
      this.setData({
        status: 'running',
        badge: `第 ${this.data.stepIndex} 步 · 共 ${PLAN_JOB_PHASES.length} 步`,
        statusTone: 'accent',
        title: job.planTitle ?? '正在为你生成训练计划',
        subtitle: job.requestSummary ?? '目标、阶段安排与每周课表一次完成，约需 4–7 分钟。',
        metrics,
        primaryText: '',
        secondaryText: '',
        applied: false,
        paused: job.pollPaused === true,
      });
      this.tick();
    },

    onPrimaryTap() {
      if (this.data.status === 'done') {
        this.triggerEvent('view');
        return;
      }
      if (this.data.status === 'failed') {
        this.triggerEvent('retry');
      }
    },

    onSecondaryTap() {
      this.triggerEvent('edit');
    },

    onResumeTap() {
      this.triggerEvent('resume');
    },
  },
});
