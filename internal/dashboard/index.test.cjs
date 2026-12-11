const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { join } = require('node:path');
const { test } = require('node:test');
const { runInNewContext } = require('node:vm');

test('auto-downtime toggles manual entry without waiting for status polling', () => {
    const html = readFileSync(join(__dirname, 'index.html'), 'utf8');
    const start = html.indexOf("var autoDowntimeChk = document.getElementById('auto_downtime');");
    const end = html.indexOf("    ['dest_ip', 'vm_ip'].forEach", start);
    assert.notEqual(start, -1);
    assert.notEqual(end, -1);
    const source = html.slice(start, end);
    const checkbox = new EventTarget();
    checkbox.checked = false;
    const classes = new Set();
    const downtime = {
        disabled: false,
        classList: {
            toggle(name, enabled) {
                if (enabled) {
                    classes.add(name);
                } else {
                    classes.delete(name);
                }
            }
        }
    };
    let cleared = 0;
    const context = {
        clearFieldState(field) {
            assert.equal(field, downtime);
            cleared++;
        },
        document: {
            getElementById(id) {
                assert.ok(id === 'auto_downtime' || id === 'downtime');
                return id === 'auto_downtime' ? checkbox : downtime;
            }
        }
    };
    runInNewContext(source, context, { timeout: 1000 });
    function expectDisabled(expected) {
        assert.equal(downtime.disabled, expected);
        assert.equal(classes.has('opacity-50'), expected);
        assert.equal(classes.has('cursor-not-allowed'), expected);
    }
    expectDisabled(false);
    checkbox.checked = true;
    checkbox.dispatchEvent(new Event('change'));
    expectDisabled(true);
    assert.equal(cleared, 1);
    checkbox.checked = false;
    checkbox.dispatchEvent(new Event('change'));
    expectDisabled(false);
    context.syncDowntimeEnabled(true);
    expectDisabled(true);
    context.syncDowntimeEnabled(false);
    expectDisabled(false);
    checkbox.checked = true;
    context.syncDowntimeEnabled(false);
    expectDisabled(true);
});

for (const [value, automatic, badInput, allowed] of [
    ['0', true, false, true],
    ['60001', true, false, true],
    ['', true, true, true],
    ['', false, false, true],
    ['1', false, false, true],
    ['60000', false, false, true],
    ['0', false, false, false],
    ['60001', false, false, false],
    ['25.5', false, false, false],
    ['1e2', false, false, false],
    ['', false, true, false]
]) {
    test(`migration downtime ${JSON.stringify(value)}, automatic=${automatic}, badInput=${badInput}`, () => {
        const html = readFileSync(join(__dirname, 'index.html'), 'utf8');
        const start = html.indexOf("    var migrateIdemKey = '';");
        const end = html.indexOf('    var loadgenType =', start);
        assert.ok(start >= 0 && end > start);
        const fields = new Map();
        const getField = (id) => {
            if (!fields.has(id)) {
                fields.set(id, {
                    id,
                    value: '',
                    disabled: false,
                    focus() {},
                    setAttribute() {},
                    removeAttribute() {}
                });
            }
            return fields.get(id);
        };
        getField('source_pod_name').value = 'source';
        getField('downtime').value = value;
        getField('downtime').validity = { badInput };
        getField('auto_downtime').checked = automatic;
        const invalid = [];
        const requests = [];
        let submit;
        const form = {
            addEventListener(event, handler) {
                if (event === 'submit') {
                    submit = handler;
                }
            },
            querySelectorAll() {
                return [];
            },
            setAttribute() {},
            removeAttribute() {}
        };
        runInNewContext(
            html.slice(start, end),
            {
                migrationForm: form,
                document: { getElementById: getField },
                getField,
                syncSourcePodFields() {},
                syncDestNodeField() {
                    return 'worker-b';
                },
                clearFieldState() {},
                markFieldInvalid(field) {
                    invalid.push(field.id);
                },
                showToast() {},
                FormData: class {
                    constructor() {
                        this[Symbol.iterator] = () => [][Symbol.iterator]();
                    }
                },
                URLSearchParams,
                window: { crypto },
                crypto,
                apiCall(url) {
                    requests.push(url);
                    return Promise.resolve({ ok: true });
                }
            },
            { timeout: 1000 }
        );
        submit({ preventDefault() {}, target: form });
        assert.deepEqual(requests, allowed ? ['/api/migrate'] : []);
        assert.deepEqual(invalid, allowed ? [] : ['downtime']);
    });
}

function statusHarness() {
    const html = readFileSync(join(__dirname, 'index.html'), 'utf8');
    const start = html.indexOf('    var fetchInFlight = false;');
    const end = html.indexOf("    document.addEventListener('visibilitychange'", start);
    assert.ok(start >= 0 && end > start);
    const elements = new Map();
    function element(id) {
        if (!elements.has(id)) {
            elements.set(id, {
                textContent: '',
                style: {},
                className: '',
                classList: { add() {}, remove() {} },
                setAttribute() {},
                removeAttribute() {},
                toggleAttribute() {},
                querySelector(selector) {
                    return element(id + selector);
                },
                get parentElement() {
                    return element(`${id}-parent`);
                }
            });
        }
        return elements.get(id);
    }
    let response;
    const context = {
        document: {
            hidden: false,
            getElementById: element,
            querySelectorAll() {
                return [];
            }
        },
        window: { addEventListener() {}, removeEventListener() {} },
        migrationForm: element('migration-form'),
        logsDiv: element('logs'),
        lastLogSeq: 0,
        lastPingSeq: 0,
        activeLogMigrationID: '',
        pingSamples: [],
        loadgenType: 'ICMP',
        loadgenTarget: '',
        wasMigrating: false,
        latencyChart: {
            data: { labels: [], datasets: [{ data: [] }] },
            update() {}
        },
        URLSearchParams,
        fetch: async () => ({ ok: true, json: async () => response }),
        ensureChart() {},
        renderProgress() {},
        syncDowntimeEnabled() {},
        showToast() {},
        console: {
            error(_message, err) {
                throw err;
            }
        }
    };
    runInNewContext(html.slice(start, end), context, { timeout: 1000 });
    return {
        element,
        async refresh(data) {
            response = { migrating: false, loadgen_running: true, loadgen_type: 'ping', ...data };
            await context.refreshStatus();
        }
    };
}

test('latency statistics clear when successful samples leave the rolling window', async () => {
    const dashboard = statusHarness();
    await dashboard.refresh({ pings: [{ latency: 12 }] });
    assert.equal(dashboard.element('stat-avg').textContent, '12.00 ms');
    assert.equal(dashboard.element('stat-max').textContent, '12.00 ms');
    await dashboard.refresh({ pings: Array.from({ length: 500 }, () => ({ error: 'Timeout' })) });
    assert.equal(dashboard.element('stat-avg').textContent, '\u2014');
    assert.equal(dashboard.element('stat-max').textContent, '\u2014');
    assert.equal(dashboard.element('stat-lost[aria-hidden]').textContent, '\u26A0 500');
    await dashboard.refresh({ pings: [{ latency: 8 }] });
    assert.equal(dashboard.element('stat-avg').textContent, '8.00 ms');
    assert.equal(dashboard.element('stat-max').textContent, '8.00 ms');
});

// humanDuration backs the history table's Duration column. A migration is
// budgeted in hours, so a seconds-only label read "14400.0s" for exactly the
// runs the tool exists for.
test('history durations keep hours, minutes and seconds readable', () => {
    const html = readFileSync(join(__dirname, 'index.html'), 'utf8');
    const start = html.indexOf('    function humanDuration(ms) {');
    const end = html.indexOf('    function renderProgress(p) {', start);
    assert.notEqual(start, -1);
    assert.notEqual(end, -1);
    const source = html.slice(start, end);
    const context = {};
    runInNewContext(`${source}\nthis.humanDuration = humanDuration;`, context, { timeout: 1000 });
    for (const [ms, want] of [
        [0, '0ms'],
        [999, '999ms'],
        [1000, '1.0s'],
        [35999, '36.0s'],
        [60000, '1m 0s'],
        [90000, '1m 30s'],
        [3599000, '59m 59s'],
        [3600000, '1h 0m 0s'],
        [14400000, '4h 0m 0s'],
        [5445000, '1h 30m 45s'],
        [-61000, '0ms'],
        [-1, '0ms'],
        [Number.NaN, '0ms'],
        [Number.POSITIVE_INFINITY, '0ms']
    ]) {
        assert.equal(context.humanDuration(ms), want, `humanDuration(${ms})`);
    }
});

// isIPAddress is the browser preflight for the dest and VM IP fields. It has
// to accept every spelling netip.ParseAddr accepts (and the CLI therefore
// migrates), not just the one form the URL parser prints back.
test('IP fields accept every spelling of one IPv6 address', () => {
    const html = readFileSync(join(__dirname, 'index.html'), 'utf8');
    const start = html.indexOf('    function isIPv4(value) {');
    const end = html.indexOf('    function validateIPField(', start);
    assert.notEqual(start, -1);
    assert.notEqual(end, -1);
    const context = {};
    runInNewContext(`${html.slice(start, end)}\nthis.isIPAddress = isIPAddress;`, context, { timeout: 1000 });
    for (const value of [
        '192.0.2.1',
        '::1',
        '0:0:0:0:0:0:0:1',
        '::',
        '0:0:0:0:0:0:0:0',
        '2001:db8::1',
        '2001:DB8::1',
        '2001:0db8:0000:0000:0000:0000:0000:0001',
        '2001:db8::0',
        '2001:db8:0:0:1::1',
        '::ffff:192.0.2.1',
        '::FFFF:192.0.2.1',
        '0:0:0:0:0:ffff:192.0.2.1',
        ' 2001:db8::1 '
    ]) {
        assert.equal(context.isIPAddress(value), true, value);
    }
    for (const value of [
        '',
        'not-an-ip',
        '192.0.2.1.5',
        '::gg',
        'fe80::1%eth0',
        '1::2::3',
        ':::1',
        '2001:db8::1:',
        '::ffff:192.0.2.256',
        '12345::1',
        '1:2:3:4:5:6:7:8:9'
    ]) {
        assert.equal(context.isIPAddress(value), false, value);
    }
});

test('history table truncates migration id by code point, not UTF-16 unit', () => {
    const html = readFileSync(join(__dirname, 'index.html'), 'utf8');
    assert.ok(!html.includes('fullId.substring(0, 8)'), 'substring(0, 8) can split a surrogate pair');
    assert.ok(
        html.includes('Array.from(fullId).slice(0, 8)'),
        'expected code-point truncation in index.html'
    );
    const context = {};
    runInNewContext('this.trunc = (s) => Array.from(s).slice(0, 8).join("");', context, { timeout: 1000 });
    assert.equal(context.trunc('\u{1F600}23456789'), '\u{1F600}2345678');
    assert.equal(context.trunc('0123456789abcdef'), '01234567');
});

// asciiLower folds ASCII only, mirroring logging.AsciiLower: dotted
// capital I (U+0130) must stay put, not fold toward "i".
test('asciiLower folds ASCII case only', () => {
    const html = readFileSync(join(__dirname, 'index.html'), 'utf8');
    const start = html.indexOf('    function asciiLower(s) {');
    const end = html.indexOf('    function classifyLog(line) {', start);
    assert.notEqual(start, -1);
    assert.notEqual(end, -1);
    const context = {};
    runInNewContext(`${html.slice(start, end)}\nthis.asciiLower = asciiLower;`, context, { timeout: 1000 });
    assert.equal(context.asciiLower('ERROR'), 'error');
    assert.equal(context.asciiLower('\u0130'), '\u0130');
    assert.equal(context.asciiLower('\u212a'), '\u212a');
    assert.ok(html.includes("destNode.normalize('NFC')"), 'expected NFC node comparison in index.html');
    assert.equal('cafe\u0301-node'.normalize('NFC'), 'caf\u00e9-node'.normalize('NFC'));
});

test('node dropdown comparisons normalize NFC', () => {
    const html = readFileSync(join(__dirname, 'index.html'), 'utf8');
    assert.ok(!html.includes('dp.node !== selectedNode'), 'strict node compare misses NFD/NFC twins');
    assert.ok(!html.includes('dOpt.value === o.dataset.node'), 'strict node hide misses NFD/NFC twins');
    assert.ok(!html.includes('destSel.value === o.dataset.node'), 'strict node check misses NFD/NFC twins');
    assert.ok(html.includes("nodesByName[n.name.normalize('NFC')]"), 'nodesByName must key by NFC');
    assert.ok(
        html.includes("nodesByName[nodeSel.value.normalize('NFC')]"),
        'nodesByName lookup must use NFC'
    );
    assert.equal('cafe\u0301-node'.normalize('NFC'), 'caf\u00e9-node'.normalize('NFC'));
});
