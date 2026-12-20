// Geometry is in screen pixels, including the window's offset. The sender
// uses coordinates in the video rectangle only (0..10000 on each axis).
export class BoardMove {
  x: number;
  y: number;
  dragged: boolean;

  constructor(x: number, y: number, dragged: boolean) {
    this.x = x;
    this.y = y;
    this.dragged = dragged;
  }
}

export class ShareBoard {
  private width: number;
  private height: number;
  private rotation: number;
  private enabled: boolean = true;

  constructor(width: number, height: number, rotation: number) {
    this.width = width;
    this.height = height;
    this.rotation = rotation;
  }

  close(): void {
    this.enabled = false;
  }

  sameDisplay(width: number, height: number, rotation: number): boolean {
    if (width !== this.width || height !== this.height || rotation !== this.rotation) this.close();
    return this.enabled;
  }

  move(values: number[], left: number, top: number, width: number, height: number): BoardMove | undefined {
    if (!this.enabled || values.length !== 5 || !Number.isFinite(left) || !Number.isFinite(top) ||
      !Number.isFinite(width) || !Number.isFinite(height) || left < 0 || top < 0 || width < 24 || height < 24 ||
      left + width > this.width || top + height > this.height) return undefined;
    for (let index = 0; index < values.length; index++) {
      if (!Number.isInteger(values[index]) || values[index] < 0 || values[index] > 10000) return undefined;
    }
    if (values[4] < 40 || values[4] > 800) return undefined;
    const x0 = this.width * values[0] / 10000 - left;
    const y0 = this.height * values[1] / 10000 - top;
    const x = this.width * values[2] / 10000 - left;
    const y = this.height * values[3] / 10000 - top;
    if (Math.min(x0, x, y0, y) < 0 || Math.max(x0, x) >= width || Math.max(y0, y) >= height) return undefined;
    return new BoardMove(x / width, y / height, x0 !== x || y0 !== y);
  }
}
