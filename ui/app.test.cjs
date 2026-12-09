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
