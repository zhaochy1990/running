import type { CoachCardMetric } from '../../utils/coachCards';

Component({
  options: {
    multipleSlots: true,
  },
  properties: {
    icon: { type: String, value: '' },
    title: { type: String, value: '' },
    subtitle: { type: String, value: '' },
    badge: { type: String, value: '' },
    meta: { type: String, value: '' },
    statusTone: { type: String, value: 'accent' },
    metrics: { type: Array, value: [] as CoachCardMetric[] },
    notes: { type: Array, value: [] as string[] },
    emptyText: { type: String, value: '' },
    buttonText: { type: String, value: '' },
    secondaryButtonText: { type: String, value: '' },
    stackedActions: { type: Boolean, value: false },
    clickable: { type: Boolean, value: false },
  },
  methods: {
    onBodyTap() {
      if (this.properties.clickable) {
        this.triggerEvent('body');
      }
    },
    onCtaTap() {
      this.triggerEvent('cta');
    },
    onSecondaryTap() {
      this.triggerEvent('secondary');
    },
  },
});
