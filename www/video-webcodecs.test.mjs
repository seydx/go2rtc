import assert from 'node:assert/strict';
import {beforeEach, test} from 'node:test';

// The DOM the WebCodecs player builds its container, controls and canvases in
class FakeElement {
    constructor(tag = 'div') {
        this.tagName = tag.toUpperCase();
        this.style = {};
        this.children = [];
        this.parentElement = null;
    }

    addEventListener() {}

    append(...nodes) {
        for (const node of nodes) this.insertBefore(node, null);
    }

    insertBefore(node, ref) {
        node.parentElement = this;
        const i = this.children.indexOf(ref);
        if (i < 0) this.children.push(node);
        else this.children.splice(i, 0, node);
        return node;
    }

    get firstChild() {
        return this.children[0] || null;
    }

    remove() {
        if (!this.parentElement) return;
        const parent = this.parentElement;
        parent.children = parent.children.filter(node => node !== this);
        this.parentElement = null;
    }

    removeAttribute(name) {
        delete this[name];
    }
}

class FakeWebSocket {
    constructor() {
        this.readyState = FakeWebSocket.OPEN;
        this.listeners = [];
    }

    addEventListener(type, handler) {
        if (type === 'message') this.listeners.push(handler);
    }

    send() {}

    close() {
        this.readyState = FakeWebSocket.CLOSED;
    }

    message(value) {
        for (const handler of this.listeners) handler({data: JSON.stringify(value)});
    }
}
FakeWebSocket.OPEN = 1;
FakeWebSocket.CLOSED = 3;

class FakeVideoDecoder {
    static isConfigSupported(config) {
        return FakeVideoDecoder.check.then(() => ({supported: true, config}));
    }

    constructor() {
        this.state = 'unconfigured';
        FakeVideoDecoder.instances.push(this);
    }

    configure() {
        this.state = 'configured';
    }

    close() {
        this.state = 'closed';
    }
}

globalThis.HTMLElement = FakeElement;
globalThis.WebSocket = FakeWebSocket;
globalThis.VideoDecoder = FakeVideoDecoder;
globalThis.window = {VideoDecoder: FakeVideoDecoder};
globalThis.document = {
    createElement: tag => new FakeElement(tag),
    addEventListener() {},
};
console.debug = () => {};

const {VideoRTC} = await import('../www/video-rtc.js');

const info = {type: 'webcodecs', value: {video: {codec: 'avc1.640029'}}};

const settle = () => new Promise(resolve => setImmediate(resolve));

function makePlayer() {
    const player = new VideoRTC();
    player.mode = 'webcodecs';
    player.video = new FakeElement('video');
    player.errors = [];
    player.onwebcodecserror = error => player.errors.push(error);
    return player;
}

// what onconnect and the open event of its websocket do
function connect(player) {
    const ws = player.ws = new FakeWebSocket();
    player.onopen();
    return ws;
}

beforeEach(() => {
    FakeVideoDecoder.instances = [];
    FakeVideoDecoder.check = Promise.resolve();
});

// A reconnect used to start a second player next to the first one, whose
// decoder kept running.
test('a reconnect replaces the webcodecs player', async () => {
    const player = makePlayer();
    connect(player).message(info);
    await settle();
    const first = player._wc;
    assert.deepEqual(player.children, [first.container]);
    assert.equal(player.video.style.display, 'none');

    connect(player).message(info);
    await settle();
    assert.notEqual(player._wc, first);
    assert.deepEqual(player.children, [player._wc.container]);
    assert.deepEqual(FakeVideoDecoder.instances.map(decoder => decoder.state), ['closed', 'configured']);
    assert.equal(player.video.style.display, 'none');
    assert.deepEqual(player.errors, []);
});

// A player destroyed while it checked the codec used to create its decoder and
// add its container afterwards, a black box over the hidden video.
test('a player destroyed during its init adds nothing', async () => {
    let check;
    FakeVideoDecoder.check = new Promise(resolve => { check = resolve; });

    const player = makePlayer();
    connect(player).message(info);
    await settle();
    player.ondisconnect();
    check();
    await settle();

    assert.deepEqual(player.children, []);
    assert.deepEqual(FakeVideoDecoder.instances, []);
    assert.equal(player.video.style.display, 'block');
    assert.deepEqual(player.errors, [], 'no error of a player that is gone');
});
