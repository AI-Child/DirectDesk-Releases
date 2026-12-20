import { common, wantAgent } from '@kit.AbilityKit';
import { BusinessError, deviceInfo } from '@kit.BasicServicesKit';
import { backgroundTaskManager } from '@kit.BackgroundTasksKit';
import { hilog } from '@kit.PerformanceAnalysisKit';

// One instance per approved screen-sharing session. Never stop another
// component's continuous task, even if an old start resolves after a restart.
export class ShareTask {
  private context: common.UIAbilityContext;
  private taskId: number = -1;
  private started: boolean = false;
  private closed: boolean = false;
  private listening: boolean = false;
  private earlyCancellations: Set<number> = new Set<number>();
  private onCancelled: () => void;

  constructor(context: common.UIAbilityContext, onCancelled: () => void) {
    this.context = context;
    this.onCancelled = onCancelled;
  }

  private cancel = (info: backgroundTaskManager.ContinuousTaskCancelInfo): void => {
    if (this.closed) return;
    if (this.taskId < 0) {
      this.earlyCancellations.add(info.id);
    } else if (info.id === this.taskId) {
      hilog.info(0, 'DirectDeskShare', 'task cancelled reason=%{public}d', info.reason);
      this.cancelled();
    }
  };

  private cancelled(): void {
    this.taskId = -1;
    this.close();
    this.onCancelled();
  }

  async start(): Promise<boolean> {
    if (this.closed || this.started || deviceInfo.sdkApiVersion < 21) return false;
    this.started = true;
    try {
      const agent = await wantAgent.getWantAgent({
        wants: [{ bundleName: this.context.abilityInfo.bundleName, abilityName: this.context.abilityInfo.name }],
        actionType: wantAgent.OperationType.START_ABILITY,
        requestCode: 32095,
        wantAgentFlags: [wantAgent.WantAgentFlags.UPDATE_PRESENT_FLAG]
      });
      if (this.closed) return false;
      const request = new backgroundTaskManager.ContinuousTaskRequest();
      // HarmonyOS groups screen recording under audioRecording. The capture
      // remains video only. There is no microphone permission or audio source.
      request.backgroundTaskModes = [backgroundTaskManager.BackgroundTaskMode.MODE_AUDIO_RECORDING];
      request.backgroundTaskSubmodes = [backgroundTaskManager.BackgroundTaskSubmode.SUBMODE_NORMAL_NOTIFICATION];
      request.wantAgent = agent;
      backgroundTaskManager.on('continuousTaskCancel', this.cancel);
      this.listening = true;
      const result = await backgroundTaskManager.startBackgroundRunning(this.context, request);
      const id = result.continuousTaskId ?? -1;
      if (this.closed) {
        if (id >= 0) await this.release(id);
        return false;
      }
      if (id < 0 || this.earlyCancellations.has(id)) {
        this.cancelled();
        return false;
      }
      this.taskId = id;
      this.earlyCancellations.clear();
      hilog.info(0, 'DirectDeskShare', 'screen recording task active');
      return true;
    } catch (e) {
      hilog.warn(0, 'DirectDeskShare', 'task unavailable code=%{public}d', (e as BusinessError).code);
      this.close();
      return false;
    }
  }

  private async release(id: number): Promise<void> {
    try {
      await backgroundTaskManager.stopBackgroundRunning(this.context, id);
    } catch (e) {
      hilog.warn(0, 'DirectDeskShare', 'task release code=%{public}d', (e as BusinessError).code);
    }
  }

  close(): void {
    if (this.closed) return;
    this.closed = true;
    if (this.listening) {
      try { backgroundTaskManager.off('continuousTaskCancel', this.cancel); } catch {}
      this.listening = false;
    }
    if (this.taskId >= 0) this.release(this.taskId);
    this.taskId = -1;
    this.earlyCancellations.clear();
  }
}
