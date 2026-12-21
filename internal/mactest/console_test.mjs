// Exercise the shipped page with a fake display and a recording socket.
import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import {runInNewContext} from 'node:vm';

const html = readFileSync(new URL('console.html', import.meta.url), 'utf8');
const elements = {}, events = [];
const element = id => elements[id] ??= {
  addEventListener(name, handler) { this[name] = handler; },
  getBoundingClientRect: () => ({left:0, top:0, width:100, height:100}),
  setPointerCapture() {}, removeAttribute() {},
};
let socket;
class WebSocket {
  static OPEN = 1;
  constructor() { socket = this; this.readyState = 1; }
  send(data) { events.push(JSON.parse(data)); }
  close() { this.readyState = 3; }
}
const window = element('window'), screen = element('screen');
screen.hidden = element('keys').hidden = true;
const document = {getElementById:element, querySelectorAll:() => []};
runInNewContext(html.match(/<script[^>]*>([\s\S]*?)<\/script>/)[1],
  {document, window, WebSocket, location:{}, URL, Blob});
function connect() {
  element('open').onclick();
  socket.onmessage({data:new Blob()});
}
function pointer(action, x = 25, id = 1, type = 'touch') {
  const e = {pointerType:type, pointerId:id, isPrimary:id === 1,
    clientX:x, clientY:50, buttons:1, timeStamp:1000};
  window['pointer'+action]?.(e);
  if (x <= 100) screen['pointer'+action](e);
}
function expect(...actions) {
  assert.deepEqual(events.splice(0), actions.map(([action,x]) =>
    ({type:'pointer', action, x, y:0.5})));
}

// Startup can span many status updates. Never enable guest input until a
// frame arrives, or automatically reopen a session on connection loss.
element('open').onclick();
socket.onmessage({data:'Starting the offline Mac…'});
assert.match(element('status').textContent, /Starting the offline Mac/);
assert.ok(screen.hidden && element('keys').hidden);
window.keydown({key:'a', code:'KeyA'});
expect();
const first = socket;
socket.onclose();
assert.equal(socket, first);
assert.equal(element('open').hidden, false);
assert.match(element('status').textContent, /before the guest was ready/);
connect();
assert.notEqual(socket, first);
assert.ok(element('open').hidden);
socket.onmessage({data:'Starting the offline Mac…'});
assert.match(element('status').textContent, /Connected/);
pointer('down');
expect();
pointer('up');
expect(['down',0.25], ['up',0.25]);
pointer('down');
pointer('move',60);
expect();
pointer('up',75);
expect(['down',0.25], ['move',0.75], ['up',0.75]);

// Pinch cancellation and trackpad zoom stay in the browser.
pointer('down');
pointer('down',80,2);
pointer('cancel');
pointer('cancel',80,2);
let zoomBlocked = false;
screen.wheel({ctrlKey:true, preventDefault() { zoomBlocked = true; }});
assert.equal(zoomBlocked, false);
expect();

// A late second finger cancels the drag even outside the image or if lifted first.
for (const x of [80,120]) {
  pointer('down');
  pointer('move',60);
  pointer('down',x,2);
  pointer('up',x,2);
  pointer('up',75);
  expect();
}
for (const interrupt of [
  () => pointer('cancel'),
  () => screen.lostpointercapture({pointerId:1}),
  () => { socket.onclose(); connect(); },
  () => pointer('move',75), // Swipe back to the start.
]) {
  pointer('down');
  interrupt();
  pointer('up');
  expect();
}

// Each drag streams its first move, even inside the last drag’s throttle window.
for (const end of ['up', 'cancel']) {
  pointer('down',25,1,'mouse');
  pointer('move',75,1,'mouse');
  expect(['down',0.25], ['move',0.75]);
  pointer('move',80,1,'mouse');
  expect();
  pointer(end,75,1,'mouse');
  expect(['up',0.75]);
}
