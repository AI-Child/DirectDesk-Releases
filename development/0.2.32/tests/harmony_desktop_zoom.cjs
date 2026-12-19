const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const [checkout, compiler] = process.argv.slice(2);
const ts = require(path.resolve(compiler));
const TouchType = { Down: 0, Move: 1, Up: 2, Cancel: 3 };
const ets = path.join(checkout, 'entry/src/main/ets');
const page = fs.readFileSync(path.join(ets, 'pages/StreamPage.ets'), 'utf8');
const start = page.indexOf('  private resetDesktopViewport(');
const end = page.indexOf('  private getDs5TouchCoordinateSpace(', start);
assert.ok(start >= 0 && end > start);
const hook = 'export class GestureHook {\n' + page.slice(start, end) + '}';
const model = fs.readFileSync(path.join(ets, 'service/input/PanZoomHandler.ets'), 'utf8');
const exportsObject = {};
const compiled = ts.transpileModule(model + '\n' + hook, { compilerOptions: {
    module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2020
} }).outputText;
vm.runInNewContext(compiled, { exports: exportsObject, TouchType, Math });

const { PanZoomHandler, GestureHook } = exportsObject;
const view = new GestureHook();
const zoom = new PanZoomHandler();
zoom.setParentSize(360, 800);
Object.assign(view, {
    desktopInput: true,
    releaseDockKeys: () => ++dockReleases,
    containerGlobalLeftVp: 20, containerGlobalTopVp: 40,
    xComponentGlobalLeftVp: 20, xComponentGlobalTopVp: 339,
    xComponentOffsetX: 0, xComponentOffsetY: 0,
    getXComponentWidthVp: () => 360, getXComponentHeightVp: () => 202,
    panZoomHandler: zoom, touchInputHandler: { cancelDesktopGesture: () => ++cancelled }
});
let cancelled = 0;
let dockReleases = 0;
const finger = (id, windowX, windowY, type) => ({ id, windowX, windowY, type, x: 0, y: 0 });
const dispatch = (type, touches, changedTouches = touches) => view.handleDesktopZoom({ type, touches, changedTouches });
const gesture = (type, x1, x2, y) => dispatch(type, [finger(1, x1, y, type), finger(2, x2, y, type)]);
const release = () => dispatch(TouchType.Up, [finger(1, 160, 440, TouchType.Move)], [finger(2, 290, 440, TouchType.Up)]);
const allUp = () => dispatch(TouchType.Up, [], [finger(1, 160, 440, TouchType.Up)]);

assert.equal(dispatch(TouchType.Down, [finger(1, 140, 440, TouchType.Down)]), false);
assert.equal(gesture(TouchType.Down, 140, 260, 440), true);
assert.equal(gesture(TouchType.Move, 80, 320, 440), true);
assert.equal(zoom.getState().scale, 2);
assert.equal(zoom.getState().translateX, -180);
assert.equal(zoom.getState().translateY, -400);
gesture(TouchType.Move, 104, 344, 470);
assert.equal(zoom.getState().translateX, -156);
assert.equal(zoom.getState().translateY, -400); // Portrait letterboxing remains centered until it fills the viewport.
const projectedTap = view.desktopMousePoint(finger(1, 84, 470, TouchType.Down));
assert.equal(projectedTap.x, 110);
assert.equal(projectedTap.y, 116);
assert.equal(release(), true);
assert.equal(dispatch(TouchType.Move, [finger(1, 160, 470, TouchType.Move)]), true);
assert.equal(allUp(), true);
assert.equal(dispatch(TouchType.Down, [finger(1, 170, 440, TouchType.Down)]), false);

zoom.reset();
gesture(TouchType.Down, 160, 240, 440);
gesture(TouchType.Move, 0, 400, 440);
assert.equal(zoom.getState().scale, 5);
gesture(TouchType.Move, 0, 400, 510);
assert.equal(zoom.getState().translateY, -1530);
gesture(TouchType.Move, -1000, -600, -3000);
assert.equal(zoom.getState().translateX, -1440);
assert.equal(zoom.getState().translateY, -1705);
assert.equal(dispatch(TouchType.Cancel, []), true);
assert.equal(cancelled, 2);
assert.equal(dispatch(TouchType.Down, [finger(1, 170, 440, TouchType.Down)]), false);

view.resetDesktopViewport();
zoom.setParentSize(800, 360);
assert.equal(dockReleases, 1);
assert.equal(cancelled, 3);
assert.equal(zoom.getState().scale, 1);
assert.equal(gesture(TouchType.Move, 100, 300, 150), true);
assert.equal(allUp(), true);
assert.equal(zoom.getState().scale, 1);
const freshTap = { ...finger(1, 180, 140, TouchType.Down), x: 27, y: 54 };
assert.equal(dispatch(TouchType.Down, [freshTap]), false);
assert.equal(view.desktopMousePoint(freshTap).x, 27);
assert.equal(view.desktopMousePoint(freshTap).y, 54);
console.log('PASS native Harmony zoom, letterboxing, click mapping, viewport resize and stale touch suppression');
