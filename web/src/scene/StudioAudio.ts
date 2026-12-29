/**
 * Pure Web Audio API spatial soundscape & tactile micro-foley for Tahoma Studio.
 * Zero external audio assets required; muted by default until toggled on by the user.
 */
class StudioAudioEngine {
  private ctx: AudioContext | null = null;
  private masterGain: GainNode | null = null;
  private noiseBuf: AudioBuffer | null = null;
  private enabled = false;

  // Ambient continuous layers
  private vinylPlaying = false;
  private vinylGain: GainNode | null = null;
  private vinylTimer: number | null = null;
  private vinylStep = 0;

  private rainActive = false;
  private rainSource: AudioBufferSourceNode | null = null;
  private rainGain: GainNode | null = null;

  private opsOsc: OscillatorNode | null = null;
  private opsGain: GainNode | null = null;

  private maticSource: AudioBufferSourceNode | null = null;
  private maticGain: GainNode | null = null;

  private lastKeyClickAt = 0;

  private ensureContext(): AudioContext | null {
    if (typeof window === "undefined") return null;
    if (!this.ctx) {
      const AC =
        window.AudioContext ||
        (window as unknown as { webkitAudioContext?: typeof AudioContext }).webkitAudioContext;
      if (!AC) return null;
      this.ctx = new AC();
      this.masterGain = this.ctx.createGain();
      this.masterGain.gain.value = this.enabled ? 0.65 : 0;
      this.masterGain.connect(this.ctx.destination);
      this.noiseBuf = this.buildPinkNoise(this.ctx, 2.5);
    }
    if (this.ctx.state === "suspended" && this.enabled) {
      void this.ctx.resume();
    }
    return this.ctx;
  }

  private buildPinkNoise(ctx: AudioContext, seconds: number): AudioBuffer {
    const len = Math.floor(ctx.sampleRate * seconds);
    const buf = ctx.createBuffer(1, len, ctx.sampleRate);
    const data = buf.getChannelData(0);
    let b0 = 0;
    let b1 = 0;
    let b2 = 0;
    let b3 = 0;
    let b4 = 0;
    let b5 = 0;
    let b6 = 0;
    for (let i = 0; i < len; i++) {
      const white = Math.random() * 2 - 1;
      b0 = 0.99886 * b0 + white * 0.0555179;
      b1 = 0.99332 * b1 + white * 0.0750759;
      b2 = 0.969 * b2 + white * 0.153852;
      b3 = 0.8665 * b3 + white * 0.3104856;
      b4 = 0.55 * b4 + white * 0.5329522;
      b5 = -0.7616 * b5 - white * 0.016898;
      data[i] = (b0 + b1 + b2 + b3 + b4 + b5 + b6 + white * 0.5362) * 0.045;
      b6 = white * 0.115926;
    }
    return buf;
  }

  public isEnabled(): boolean {
    return this.enabled;
  }

  public setEnabled(next: boolean): void {
    this.enabled = next;
    const ctx = this.ensureContext();
    if (!ctx || !this.masterGain) return;
    if (next && ctx.state === "suspended") {
      void ctx.resume();
    }
    const now = ctx.currentTime;
    this.masterGain.gain.cancelScheduledValues(now);
    this.masterGain.gain.setTargetAtTime(next ? 0.65 : 0.0001, now, 0.08);
    if (next) {
      this.syncRain();
      this.syncOpsHum();
      this.syncMaticHum();
      if (this.vinylPlaying) this.startVinylLoop();
    } else {
      this.stopVinylLoop();
    }
  }

  public setRainActive(active: boolean): void {
    this.rainActive = active;
    if (this.enabled) this.syncRain();
  }

  private syncRain(): void {
    if (!this.ctx || !this.masterGain || !this.noiseBuf) return;
    if (this.rainActive && !this.rainSource) {
      const src = this.ctx.createBufferSource();
      src.buffer = this.noiseBuf;
      src.loop = true;

      const filter = this.ctx.createBiquadFilter();
      filter.type = "bandpass";
      filter.frequency.value = 1150;
      filter.Q.value = 0.65;

      const gain = this.ctx.createGain();
      gain.gain.value = 0.0001;
      gain.gain.setTargetAtTime(0.11, this.ctx.currentTime, 0.5);

      src.connect(filter);
      filter.connect(gain);
      gain.connect(this.masterGain);
      src.start();
      this.rainSource = src;
      this.rainGain = gain;
    } else if (!this.rainActive && this.rainSource && this.rainGain) {
      const now = this.ctx.currentTime;
      const src = this.rainSource;
      this.rainGain.gain.setTargetAtTime(0.0001, now, 0.25);
      window.setTimeout(() => {
        try {
          src.stop();
          src.disconnect();
        } catch {
          // ignore
        }
      }, 600);
      this.rainSource = null;
      this.rainGain = null;
    }
  }

  private syncOpsHum(): void {
    if (!this.ctx || !this.masterGain || this.opsOsc) return;
    const osc = this.ctx.createOscillator();
    osc.type = "triangle";
    osc.frequency.value = 82;

    const filter = this.ctx.createBiquadFilter();
    filter.type = "lowpass";
    filter.frequency.value = 180;

    const gain = this.ctx.createGain();
    gain.gain.value = 0.0001;

    osc.connect(filter);
    filter.connect(gain);
    gain.connect(this.masterGain);
    osc.start();
    this.opsOsc = osc;
    this.opsGain = gain;
  }

  private syncMaticHum(): void {
    if (!this.ctx || !this.masterGain || !this.noiseBuf || this.maticSource) return;
    const src = this.ctx.createBufferSource();
    src.buffer = this.noiseBuf;
    src.loop = true;

    const lp = this.ctx.createBiquadFilter();
    lp.type = "bandpass";
    lp.frequency.value = 340;
    lp.Q.value = 1.8;

    const gain = this.ctx.createGain();
    gain.gain.value = 0.0001;

    src.connect(lp);
    lp.connect(gain);
    gain.connect(this.masterGain);
    src.start();
    this.maticSource = src;
    this.maticGain = gain;
  }

  public setVinylPlaying(playing: boolean): void {
    this.vinylPlaying = playing;
    if (playing && this.enabled) {
      this.ensureContext();
      this.startVinylLoop();
    } else {
      this.stopVinylLoop();
    }
  }

  private startVinylLoop(): void {
    if (this.vinylTimer !== null) return;
    const ctx = this.ensureContext();
    if (!ctx || !this.masterGain) return;
    if (!this.vinylGain) {
      this.vinylGain = ctx.createGain();
      this.vinylGain.gain.value = 0.14;
      this.vinylGain.connect(this.masterGain);
    }

    // Warm jazz-loft Rhodes progression (Fmaj7 -> Em7 -> Dm9 -> Cmaj9)
    const chords = [
      [174.61, 220.0, 261.63, 329.63],
      [164.81, 196.0, 246.94, 293.66],
      [146.83, 174.61, 220.0, 261.63, 329.63],
      [130.81, 164.81, 196.0, 246.94, 293.66],
    ];

    const playChord = () => {
      if (!this.enabled || !this.vinylPlaying || !this.ctx || !this.vinylGain) return;
      const notes = chords[this.vinylStep % chords.length];
      this.vinylStep++;
      const now = this.ctx.currentTime;

      notes.forEach((freq, idx) => {
        if (!this.ctx || !this.vinylGain) return;
        const osc = this.ctx.createOscillator();
        osc.type = "sine";
        osc.frequency.value = freq;
        const osc2 = this.ctx.createOscillator();
        osc2.type = "triangle";
        osc2.frequency.value = freq * 2;

        const lp = this.ctx.createBiquadFilter();
        lp.type = "lowpass";
        lp.frequency.value = 740;

        const env = this.ctx.createGain();
        const t0 = now + idx * 0.045;
        env.gain.setValueAtTime(0.0001, t0);
        env.gain.linearRampToValueAtTime(0.09, t0 + 0.09);
        env.gain.exponentialRampToValueAtTime(0.0008, t0 + 2.75);

        const g2 = this.ctx.createGain();
        g2.gain.value = 0.16;

        osc.connect(lp);
        osc2.connect(g2);
        g2.connect(lp);
        lp.connect(env);
        env.connect(this.vinylGain);

        osc.start(t0);
        osc2.start(t0);
        osc.stop(t0 + 2.85);
        osc2.stop(t0 + 2.85);
      });
    };

    playChord();
    this.vinylTimer = window.setInterval(playChord, 2900);
  }

  private stopVinylLoop(): void {
    if (this.vinylTimer !== null) {
      window.clearInterval(this.vinylTimer);
      this.vinylTimer = null;
    }
  }

  /** Called smoothly from the 3D frame loop to spatialize vinyl, Ops hum, Matic whisper-hum, and keyboard clacks. */
  public updateSpatial(opts: {
    closestTypingDist: number;
    vinylDist: number;
    opsDist: number;
    maticDist?: number;
    maticActive?: boolean;
    nowSec: number;
  }): void {
    if (!this.enabled || !this.ctx || !this.masterGain) return;
    const now = this.ctx.currentTime;

    if (this.vinylGain) {
      const att = Math.max(0.18, Math.min(1, 1 - (opts.vinylDist - 2.5) / 14));
      this.vinylGain.gain.setTargetAtTime(this.vinylPlaying ? 0.16 * att : 0.0001, now, 0.25);
    }

    if (this.opsGain) {
      const opsAtt = Math.max(0, Math.min(1, 1 - (opts.opsDist - 1.5) / 8.5));
      this.opsGain.gain.setTargetAtTime(opsAtt * 0.035, now, 0.25);
    }

    if (this.maticGain) {
      const mDist = opts.maticDist ?? 99;
      const mAtt = opts.maticActive ? Math.max(0, Math.min(1, 1 - (mDist - 0.6) / 3.4)) : 0;
      this.maticGain.gain.setTargetAtTime(mAtt * 0.055, now, 0.2);
    }

    // Tactile soft mechanical keyboard click when close to an actively typing coworker
    if (opts.closestTypingDist < 4.8 && opts.nowSec - this.lastKeyClickAt > 0.11 + Math.random() * 0.11) {
      this.lastKeyClickAt = opts.nowSec;
      const prox = Math.max(0.08, 1 - opts.closestTypingDist / 5.0);
      this.playMechKeyClick(prox * 0.075);
    }
  }

  private playMechKeyClick(volume: number): void {
    if (!this.ctx || !this.masterGain || !this.noiseBuf) return;
    const now = this.ctx.currentTime;
    const src = this.ctx.createBufferSource();
    src.buffer = this.noiseBuf;
    const bp = this.ctx.createBiquadFilter();
    bp.type = "bandpass";
    bp.frequency.value = 2100 + Math.random() * 900;
    bp.Q.value = 3.2;

    const env = this.ctx.createGain();
    env.gain.setValueAtTime(volume, now);
    env.gain.exponentialRampToValueAtTime(0.0001, now + 0.026);

    src.connect(bp);
    bp.connect(env);
    env.connect(this.masterGain);
    src.start(now, Math.random() * 1.4, 0.035);
  }

  public playFootstep(surface: "oak" | "travertine" | "slate"): void {
    if (!this.enabled) return;
    const ctx = this.ensureContext();
    if (!ctx || !this.masterGain || !this.noiseBuf) return;
    const now = ctx.currentTime;

    const src = ctx.createBufferSource();
    src.buffer = this.noiseBuf;
    const filt = ctx.createBiquadFilter();
    filt.type = "bandpass";
    filt.frequency.value =
      surface === "oak" ? 310 + Math.random() * 70 : surface === "travertine" ? 880 + Math.random() * 140 : 480 + Math.random() * 90;
    filt.Q.value = surface === "travertine" ? 2.4 : 1.4;

    const env = ctx.createGain();
    env.gain.setValueAtTime(0.065, now);
    env.gain.exponentialRampToValueAtTime(0.0001, now + 0.065);

    src.connect(filt);
    filt.connect(env);
    env.connect(this.masterGain);
    src.start(now, Math.random() * 1.2, 0.08);
  }

  public playBell(): void {
    if (!this.enabled) return;
    const ctx = this.ensureContext();
    if (!ctx || !this.masterGain) return;
    const now = ctx.currentTime;
    const freqs = [1174.66, 2349.32, 3520.0];
    freqs.forEach((f, idx) => {
      const osc = ctx.createOscillator();
      osc.type = "sine";
      osc.frequency.value = f;
      const env = ctx.createGain();
      env.gain.setValueAtTime(0.14 / (idx + 1), now);
      env.gain.exponentialRampToValueAtTime(0.0002, now + 1.45 - idx * 0.25);
      osc.connect(env);
      env.connect(this.masterGain!);
      osc.start(now);
      osc.stop(now + 1.5);
    });
  }

  public playCelebration(): void {
    if (!this.enabled) return;
    const ctx = this.ensureContext();
    if (!ctx || !this.masterGain) return;
    const now = ctx.currentTime;
    const notes = [523.25, 659.25, 783.99, 1046.5];
    notes.forEach((f, idx) => {
      const t0 = now + idx * 0.075;
      const osc = ctx.createOscillator();
      osc.type = "triangle";
      osc.frequency.value = f;
      const env = ctx.createGain();
      env.gain.setValueAtTime(0.0001, t0);
      env.gain.linearRampToValueAtTime(0.11, t0 + 0.015);
      env.gain.exponentialRampToValueAtTime(0.0002, t0 + 0.55);
      osc.connect(env);
      env.connect(this.masterGain!);
      osc.start(t0);
      osc.stop(t0 + 0.6);
    });
  }

  public playEspressoPour(): void {
    if (!this.enabled) return;
    const ctx = this.ensureContext();
    if (!ctx || !this.masterGain || !this.noiseBuf) return;
    const now = ctx.currentTime;

    const src = ctx.createBufferSource();
    src.buffer = this.noiseBuf;
    const bp = ctx.createBiquadFilter();
    bp.type = "bandpass";
    bp.frequency.setValueAtTime(1600, now);
    bp.frequency.exponentialRampToValueAtTime(2600, now + 0.65);
    bp.Q.value = 1.6;

    const env = ctx.createGain();
    env.gain.setValueAtTime(0.001, now);
    env.gain.linearRampToValueAtTime(0.13, now + 0.12);
    env.gain.exponentialRampToValueAtTime(0.0002, now + 0.85);

    src.connect(bp);
    bp.connect(env);
    env.connect(this.masterGain);
    src.start(now, 0.2, 0.9);
  }

  public playPetChirp(): void {
    if (!this.enabled) return;
    const ctx = this.ensureContext();
    if (!ctx || !this.masterGain) return;
    const now = ctx.currentTime;
    [587.33, 880].forEach((f, idx) => {
      const t0 = now + idx * 0.09;
      const osc = ctx.createOscillator();
      osc.type = "sine";
      osc.frequency.setValueAtTime(f, t0);
      osc.frequency.exponentialRampToValueAtTime(f * 1.18, t0 + 0.11);
      const env = ctx.createGain();
      env.gain.setValueAtTime(0.11, t0);
      env.gain.exponentialRampToValueAtTime(0.0002, t0 + 0.16);
      osc.connect(env);
      env.connect(this.masterGain!);
      osc.start(t0);
      osc.stop(t0 + 0.18);
    });
  }

  public playMaticChirp(): void {
    if (!this.enabled) return;
    const ctx = this.ensureContext();
    if (!ctx || !this.masterGain) return;
    const now = ctx.currentTime;
    [698.46, 932.33, 1046.5].forEach((f, idx) => {
      const t0 = now + idx * 0.065;
      const osc = ctx.createOscillator();
      osc.type = "sine";
      osc.frequency.value = f;
      const env = ctx.createGain();
      env.gain.setValueAtTime(0.085, t0);
      env.gain.exponentialRampToValueAtTime(0.0002, t0 + 0.15);
      osc.connect(env);
      env.connect(this.masterGain!);
      osc.start(t0);
      osc.stop(t0 + 0.17);
    });
  }

  public playPaperPlane(): void {
    if (!this.enabled) return;
    const ctx = this.ensureContext();
    if (!ctx || !this.masterGain || !this.noiseBuf) return;
    const now = ctx.currentTime;
    const src = ctx.createBufferSource();
    src.buffer = this.noiseBuf;
    const bp = ctx.createBiquadFilter();
    bp.type = "bandpass";
    bp.frequency.setValueAtTime(420, now);
    bp.frequency.exponentialRampToValueAtTime(1450, now + 0.24);
    bp.Q.value = 2.2;
    const env = ctx.createGain();
    env.gain.setValueAtTime(0.001, now);
    env.gain.linearRampToValueAtTime(0.08, now + 0.08);
    env.gain.exponentialRampToValueAtTime(0.0002, now + 0.34);
    src.connect(bp);
    bp.connect(env);
    env.connect(this.masterGain);
    src.start(now, 0.5, 0.38);
  }
}

export const studioAudio = new StudioAudioEngine();
