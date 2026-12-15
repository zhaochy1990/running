import type { CoachCardView } from '../../utils/coachCards';
import type { PlanJobCardView } from '../../utils/planJobCards';

Component({
  properties: {
    card: { type: Object, value: null as CoachCardView | null },
    planJob: { type: Object, value: null as PlanJobCardView | null },
    readonly: { type: Boolean, value: false },
  },
  methods: {
    onBodyTap() {
      if (this.properties.readonly) return;
      this.triggerEvent('open');
    },
    onCtaTap() {
      if (this.properties.readonly) return;
      this.triggerEvent('cta');
    },
    onSecondaryTap() {
      if (this.properties.readonly) return;
      this.triggerEvent('secondary');
    },
    onSubOpen(e: WechatMiniprogram.TouchEvent) {
      if (this.properties.readonly) return;
      const url = e.currentTarget.dataset.url as string | undefined;
      if (url) {
        this.triggerEvent('subopen', { url });
      }
    },
    onPlanFormSubmit(e: WechatMiniprogram.CustomEvent) {
      this.triggerEvent('formsubmit', e.detail);
    },
    onPlanJobRetry() {
      this.triggerEvent('jobretry');
    },
    onPlanJobView() {
      this.triggerEvent('jobview');
    },
    onPlanJobEdit() {
      this.triggerEvent('jobedit');
    },
    onPlanJobResume() {
      this.triggerEvent('jobresume');
    },
    submitFailed() {
      const form = this.selectComponent('#plan-form') as { submitFailed?: () => void } | null;
      form?.submitFailed?.();
    },
    reopenForm(values?: unknown) {
      const form = this.selectComponent('#plan-form') as { reopenForm?: (next?: unknown) => void } | null;
      form?.reopenForm?.(values);
    },
  },
});
