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
          settings: ({ section }) => calls.push(section),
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
      assert.deepEqual(calls, [inWorkspace ? (action === "setup" ? "setup" : "scripts") : scripts]);
    });
  }
}
