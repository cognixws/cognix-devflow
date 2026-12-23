const { readFileSync } = require("node:fs");
const assert = require("node:assert/strict");
const { test } = require("node:test");
const { runInNewContext } = require("node:vm");

const app = readFileSync(require.resolve("./app.js"), "utf8");
const workspace = { id: "work+space", name: "Smoke repo" };
const scripts = "https://host.test/#/workspaces/work%2Bspace/settings?section=scripts";

for (const state of ["untrusted", "no-contract", "invalid"]) {
  for (const inWorkspace of [false, true]) {
    test(`${state} from ${inWorkspace ? "workspace" : "Apps"} has one working action`, async () => {
      const listeners = {};
      const calls = [];
      const root = {
        innerHTML: "",
        addEventListener: (event, listener) => { listeners[event] = listener; },
        setAttribute() {},
        classList: { toggle() {} },
      };
      const doors = {
        process: { request: async (path) => ({ status: 200, body: JSON.stringify(
          path === "/page/workspaces" ? { workspaces: [workspace] } : { state }
        ) }) },
        context: { current: () => inWorkspace ? { workspace } : {}, onChange() {} },
        workspace: inWorkspace ? {
          settings: (opts) => calls.push(opts.section + "@" + opts.workspace),
          newAgent: () => calls.push("setup"),
        } : null,
        links: { open: (url) => calls.push(url) },
      };
      await runInNewContext(app, {
        document: { getElementById: (id) => id === "root" ? root : {}, addEventListener() {} },
        window: {}, location: { origin: "https://host.test" },
        picode: { use: async (door) => doors[door] },
        setTimeout() {}, clearTimeout() {},
      });
      await new Promise(setImmediate);
      const actions = [...root.innerHTML.matchAll(/data-act="([^"]+)"/g)].map((match) => match[1]);
      const action = inWorkspace && state === "no-contract" ? "setup" : "review";
      assert.deepEqual(actions, [action]);
      listeners.click({ target: { closest: (sel) => sel === "[data-act]" ? { dataset: { act: action } } : null } });
      assert.deepEqual(calls, [inWorkspace ? (action === "setup" ? "setup" : "scripts@" + workspace.id) : scripts]);
    });
  }
}

// Card 283: a door that refuses used to leave the page unchanged. The page
// now says the refusal in its own alert line, dock and workspace alike.
test("a refused workspace door is shown in the page", async () => {
  const listeners = {};
  const root = {
    innerHTML: "",
    addEventListener: (event, listener) => { listeners[event] = listener; },
    setAttribute() {},
    classList: { toggle() {} },
  };
  const doors = {
    process: { request: async (path) => ({ status: 200, body: JSON.stringify(
      path === "/page/workspaces" ? { workspaces: [workspace] } : { state: "untrusted" }
    ) }) },
    context: { current: () => ({ workspace }), onChange() {} },
    workspace: {
      settings: async () => { throw new Error("this page cannot open that place"); },
      newAgent: () => {},
    },
    links: { open: () => {} },
  };
  await runInNewContext(app, {
    document: { getElementById: (id) => id === "root" ? root : {}, addEventListener() {} },
    window: {}, location: { origin: "https://host.test" },
    picode: { use: async (door) => doors[door] },
    setTimeout() {}, clearTimeout() {},
  });
  await new Promise(setImmediate);
  listeners.click({ target: { closest: (sel) => sel === "[data-act]" ? { dataset: { act: "review" }, textContent: "Review" } : null } });
  await new Promise(setImmediate);
  assert.match(root.innerHTML, /role="alert"/);
  assert.match(root.innerHTML, /Settings\. Select Review to try again\./);
});

// The same refusal in a state whose button says "Open settings": the alert
// names that control, not a Review button that is not on screen.
test("a refusal names the control that is actually on screen", async () => {
  const listeners = {};
  const root = {
    innerHTML: "",
    addEventListener: (event, listener) => { listeners[event] = listener; },
    setAttribute() {},
    classList: { toggle() {} },
  };
  const doors = {
    process: { request: async (path) => ({ status: 200, body: JSON.stringify(
      path === "/page/workspaces" ? { workspaces: [workspace] } : { state: "invalid", message: "bad contract" }
    ) }) },
    context: { current: () => ({ workspace }), onChange() {} },
    workspace: { settings: async () => { throw new Error("refused"); }, newAgent: () => {} },
    links: { open: () => {} },
  };
  await runInNewContext(app, {
    document: { getElementById: (id) => id === "root" ? root : {}, addEventListener() {} },
    window: {}, location: { origin: "https://host.test" },
    picode: { use: async (door) => doors[door] },
    setTimeout() {}, clearTimeout() {},
  });
  await new Promise(setImmediate);
  assert.match(root.innerHTML, /data-act="review">Open settings</);
  listeners.click({ target: { closest: (sel) => sel === "[data-act]" ? { dataset: { act: "review" }, textContent: "Open settings" } : null } });
  await new Promise(setImmediate);
  assert.match(root.innerHTML, /role="alert"/);
  assert.match(root.innerHTML, /Settings\. Select Open settings to try again\./);
});

// The dock now gets the workspace door for Settings; it must not offer the
// setup agent, which is workspace-only, when the contract is missing.
test("the dock offers Open settings, not the setup agent, without a contract", async () => {
  const listeners = {};
  const calls = [];
  const root = {
    innerHTML: "",
    addEventListener: (event, listener) => { listeners[event] = listener; },
    setAttribute() {},
    classList: { toggle() {} },
  };
  const doors = {
    process: { request: async (path) => ({ status: 200, body: JSON.stringify(
      path === "/page/workspaces" ? { workspaces: [workspace] } : { state: "no-contract" }
    ) }) },
    context: { current: () => ({ source: "dock" }), onChange() {} },
    workspace: {
      settings: (opts) => calls.push(opts.section + "@" + opts.workspace),
      newAgent: () => calls.push("setup"),
    },
    links: { open: (url) => calls.push(url) },
  };
  await runInNewContext(app, {
    document: { getElementById: (id) => id === "root" ? root : {}, addEventListener() {} },
    window: {}, location: { origin: "https://host.test" },
    picode: { use: async (door) => doors[door] },
    setTimeout() {}, clearTimeout() {},
  });
  await new Promise(setImmediate);
  const actions = [...root.innerHTML.matchAll(/data-act="([^"]+)"/g)].map((match) => match[1]);
  assert.deepEqual(actions, ["review"]);
  listeners.click({ target: { closest: (sel) => sel === "[data-act]" ? { dataset: { act: "review" } } : null } });
  assert.deepEqual(calls, ["scripts@" + workspace.id]);
});

// Card 381: the dock's "Dev flow" tab is the whole page. With several
// workspaces and no context one it asks first; the host's tab names it.
test("the dock with several workspaces asks for one first, no visible h1", async () => {
  const root = {
    innerHTML: "",
    addEventListener() {},
    setAttribute() {},
    classList: { toggle(name, on) { if (name === "in-dock") root.inDock = on; } },
  };
  const board = { state: "ready", checks: 2, main: "main", inFlight: [{ branch: "feat/x", path: "/w/x", agent: "Builder", ahead: 1, behind: 0, checks: { is: "passed", text: "Passed" }, close: { is: "owed", text: "Owed" }, land: { is: "", text: "" } }], topics: [], notes: [], hooks: { on: true } };
  const doors = {
    process: { request: async (path) => ({ status: 200, body: JSON.stringify(
      path === "/page/workspaces" ? { workspaces: [workspace, { id: "two", name: "Two" }] } : board
    ) }) },
    context: { current: () => ({ source: "dock" }), onChange() {} },
    workspace: null,
    links: { open() {} },
  };
  await runInNewContext(app, {
    document: { getElementById: (id) => id === "root" ? root : {}, addEventListener() {} },
    window: {}, location: { origin: "https://host.test" },
    picode: { use: async (door) => doors[door] },
    setTimeout() {}, clearTimeout() {},
  });
  await new Promise(setImmediate);
  // Two workspaces and no context one: the picker asks first.
  assert.match(root.innerHTML, /Choose a workspace/);
  assert.doesNotMatch(root.innerHTML, /<h1>Dev flow<\/h1>/);
  assert.equal(root.inDock, true);
});

test("the dock opens on Board with the tabs and the picker in one row", async () => {
  const listeners = {};
  const root = {
    innerHTML: "",
    addEventListener: (event, listener) => { listeners[event] = listener; },
    setAttribute() {},
    classList: { toggle() {} },
  };
  const board = { state: "ready", checks: 2, main: "main", inFlight: [{ branch: "feat/x", path: "/w/x", agent: "Builder", ahead: 1, behind: 0, checks: { is: "passed", text: "Passed" }, close: { is: "closed", text: "Closed", note: "no target rubric" }, land: { is: "", text: "" } }], topics: [], notes: [], hooks: { on: true } };
  const doors = {
    process: { request: async (path) => ({ status: 200, body: JSON.stringify(
      path === "/page/workspaces" ? { workspaces: [workspace, { id: "two", name: "Two" }] } : board
    ) }) },
    context: { current: () => ({ source: "dock" }), onChange() {} },
    workspace: null,
    links: { open() {} },
  };
  await runInNewContext(app, {
    document: { getElementById: (id) => id === "root" ? root : {}, addEventListener() {} },
    window: {}, location: { origin: "https://host.test" },
    picode: { use: async (door) => doors[door] },
    setTimeout() {}, clearTimeout() {},
  });
  await new Promise(setImmediate);
  listeners.click({ target: { closest: (sel) => sel === "[data-pick]" ? { dataset: { pick: workspace.id } } : null } });
  await new Promise(setImmediate);
  const html = root.innerHTML;
  assert.match(html, /data-label="Close">.*Closed<\/span><span class="sub">no target rubric<\/span>/);
  assert.match(html, /class="head dock-head"><h1 class="visually-hidden">Dev flow<\/h1><div class="seg" role="tablist"/);
  assert.match(html, /aria-selected="true" data-tab="board">Board/);
  assert.match(html, /data-tab="queue">Queue/);
  assert.match(html, /<select class="wspick"/);
  assert.match(html, /<\/div><p class="summary">2 checks · lands on <span class="mono">main<\/span><\/p><select/, "the summary rides the sticky row");
  assert.ok(html.indexOf("In flight") < html.indexOf("is protected here"), "In flight comes before the protection tile");
});

// The Queue tab's runs: what waits is in order, the person moves it to the
// front or cancels it, and a cancel asks first.
const queuePage = async (answers = {}) => {
  const listeners = {}, posts = [];
  const root = {
    innerHTML: "", addEventListener: (event, listener) => { listeners[event] = listener; },
    setAttribute() {}, classList: { toggle() {} }, querySelector: () => null,
  };
  const live = {};
  const run = (id, more) => ({ id, kind: "close", branch: "feat/" + id, is: "none", text: "", started: new Date().toISOString(), ...more });
  const queue = {
    state: "ready", main: "main", bound: true, rows: [], verdicts: [run("old", { is: "none", text: "Cancelled", title: "By you", ended: new Date().toISOString(), seconds: 3 })],
    running: [run("one", { is: "running", text: "Running", agent: "Leticia", title: "gate: 12 of 40 <b>", actions: ["cancel"] }), run("land", { kind: "land", is: "running", text: "Running" })],
    waiting: [run("two", { kind: "check", place: 2, text: "2nd in line", agent: "Wanda", actions: ["next", "cancel"] }), run("three", { place: 3, text: "3rd in line", agent: "You", actions: ["next", "cancel"] })],
    ...answers.queue,
  };
  const doors = {
    process: { request: async (path, opts) => {
      if (opts?.method === "POST") { posts.push([path, opts.body]); return answers.post ? await answers.post() : { status: 200, body: "{}" }; }
      return { status: 200, body: JSON.stringify(path.startsWith("/page/queue") ? queue : { state: "ready", inFlight: [] }) };
    } },
    context: { current: () => ({ workspace }), onChange() {} },
  };
  await runInNewContext(app, {
    document: { getElementById: (id) => id === "root" ? root : live, addEventListener() {} },
    window: {}, location: { origin: "https://host.test" }, picode: { use: async (door) => doors[door] },
    setTimeout() {}, clearTimeout() {},
  });
  const settle = () => new Promise(setImmediate);
  await settle();
  const click = (sel, dataset) => listeners.click({ target: { closest: (s) => s === sel ? { dataset } : null } });
  click("[data-tab]", { tab: "queue" });
  await settle();
  return { root, live, posts, settle, act: (act, run) => click("[data-act]", { act, run }), key: (key) => listeners.keydown({ key, target: { closest: () => null } }) };
};
const part = (html, from, to) => html.slice(html.indexOf(`<h2>${from}</h2>`), html.indexOf(`<h2>${to}</h2>`));

test("the queue lists what runs and what waits, with what can be done to each", async () => {
  const { root } = await queuePage();
  const running = part(root.innerHTML, "Running now", "Waiting to run"), waiting = part(root.innerHTML, "Waiting to run", "Land queue");
  assert.match(running, /Leticia · gate: 12 of 40 &lt;b&gt;/);
  assert.deepEqual([...running.matchAll(/data-act="([^"]+)" data-run="([^"]+)"/g)].map((m) => m[1] + " " + m[2]), ["r-cancel one"]);
  assert.deepEqual([...waiting.matchAll(/data-act="([^"]+)" data-run="([^"]+)"/g)].map((m) => m[1] + " " + m[2]), ["r-next two", "r-cancel two", "r-next three", "r-cancel three"]);
  assert.match(waiting, /aria-label="Next: Check of feat\/two"/);
  assert.match(waiting, /Runs of other workspaces wait in the same list\./, "the first place is not shown here");
  assert.doesNotMatch(root.innerHTML.slice(root.innerHTML.indexOf("Recent verdicts")), /data-run/);
  const alone = await queuePage({ queue: { waiting: [{ id: "x", kind: "close", place: 1, text: "1st in line", actions: ["cancel"] }] } });
  assert.doesNotMatch(alone.root.innerHTML, /other workspaces|r-next/);
  const older = await queuePage({ queue: { waiting: undefined } });
  assert.doesNotMatch(older.root.innerHTML, /Waiting to run/);
});

test("a cancel asks first, says it is under way and names a refusal", async () => {
  let answer;
  const page = await queuePage({ post: () => new Promise((resolve) => { answer = resolve; }) });
  page.act("r-cancel", "one");
  assert.match(page.root.innerHTML, /Cancel this close of <span class="mono">feat\/one<\/span>\? Its checks stop and it gives no result\./);
  assert.match(page.root.innerHTML, />Cancel close<\/button><button type="button" data-act="r-cancel-no">Keep running</);
  for (const leave of [() => page.act("r-cancel-no"), () => page.key("Escape")]) {
    page.act("r-cancel", "one");
    leave();
    assert.doesNotMatch(page.root.innerHTML, /Cancel this close/);
  }
  assert.deepEqual(page.posts, []);
  page.act("r-cancel", "two");
  assert.match(page.root.innerHTML, /Cancel this check of <span class="mono">feat\/two<\/span>\? It leaves the list and gives no result\..*Keep waiting/s);
  page.act("r-cancel-yes", "two");
  assert.equal(page.posts.length, 1);
  assert.equal(page.posts[0][0], "/page/runs?workspace=work%2Bspace");
  assert.equal(JSON.stringify(page.posts[0][1]), '{"run":"two","action":"cancel"}');
  assert.match(page.root.innerHTML, /aria-busy="true">(?:(?!<\/li>).)*feat\/two(?:(?!<\/li>).)*Cancelling…/s);
  assert.doesNotMatch(page.root.innerHTML, /data-run="two"/, "no second press");
  answer({ status: 409, body: JSON.stringify({ error: "This check had already ended." }) });
  await page.settle(); await page.settle();
  assert.match(page.root.innerHTML, /role="alert">This check had already ended\./);
  page.act("r-next", "three");
  assert.match(page.root.innerHTML, /Moving…/);
  answer({ status: 200, body: "{}" });
  await page.settle(); await page.settle();
  assert.equal(JSON.stringify(page.posts[1][1]), '{"run":"three","action":"next"}');
  assert.equal(page.live.textContent, "Moved to the front.");
  assert.doesNotMatch(page.root.innerHTML, /role="alert"|Moving…/);
});
