"use strict";

const byID = (id) => document.getElementById(id);
const part = encodeURIComponent;
const reviews = byID("review-list");
const reviewStatus = byID("review-status");
const project = byID("project");
const build = byID("build");
const buildOutput = byID("build-output");
const activityOutput = byID("activity-output");
const activityProject = byID("activity-project");
const connection = byID("connection");
const approvals = byID("approvals");
const count = byID("count");
const notificationButton = byID("approval-notifications");
const theme = byID("theme");
const themeKey = "stackbridge-theme";
const tabs = [...document.querySelectorAll(".log-tabs [role=tab]")];
const pendingLogs = new Map();
let displayedActivity = "";
const approvalNotifications = new Map();
const notificationsSupported = window.isSecureContext && "Notification" in window;

function updateNotificationButton() {
  const permission = Notification.permission;
  notificationButton.disabled = permission !== "default";
  notificationButton.textContent = permission === "granted" ? "Notifications enabled"
    : permission === "denied" ? "Notifications blocked" : "Enable notifications";
}

if (notificationsSupported) {
  notificationButton.hidden = false;
  updateNotificationButton();
  window.addEventListener("focus", updateNotificationButton);
  notificationButton.addEventListener("click", async () => {
    notificationButton.disabled = true;
    try {
      await Notification.requestPermission();
      updateNotificationButton();
      await refreshReviews();
    } catch {
      notificationButton.disabled = false;
      notificationButton.textContent = "Retry enabling notifications";
    }
  });
}

try {
  const savedTheme = localStorage.getItem(themeKey);
  if (savedTheme === "light" || savedTheme === "dark") theme.value = savedTheme;
} catch {
  // The theme still works when browser storage is blocked.
}
document.documentElement.dataset.theme = theme.value;
theme.addEventListener("change", () => {
  document.documentElement.dataset.theme = theme.value;
  try {
    localStorage.setItem(themeKey, theme.value);
  } catch {
    // Keep the new theme for this page.
  }
});

async function request(path, options) {
  const response = await fetch(path, options);
  if (!response.ok) {
    throw new Error((await response.text()).trim() || response.statusText);
  }
  return response.json();
}

function element(tag, text) {
  const node = document.createElement(tag);
  node.textContent = text;
  return node;
}

function renderActivity(text) {
  const entries = [];
  let entry;
  for (const rawLine of text.split("\n")) {
    const line = rawLine.trim();
    if (!line) {
      entry = null;
      continue;
    }

    // The audit formatter prefixes new entries with the host's local timestamp.
    const heading = /^(\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2})(?:\s+|$)(.*)$/.exec(line);
    if (heading || !entry) {
      entry = document.createElement("div");
      entry.className = "activity-entry";
      entries.push(entry);
    }
    if (heading) {
      const time = element("time", heading[1]);
      time.dateTime = heading[1].replace(" ", "T");
      const summary = element("div", heading[2]);
      summary.className = "activity-summary";
      entry.append(time, summary);
    } else {
      entry.append(element("div", line));
    }
  }
  activityOutput.replaceChildren(...entries.reverse());
}

function setLog(node, text, first = false) {
  if (node.closest("[role=tabpanel]").hidden) {
    pendingLogs.set(node, {text, first: first || pendingLogs.get(node)?.first});
    return;
  }
  const isActivity = node === activityOutput;
  if ((isActivity ? displayedActivity : node.textContent) === text) {
    if (first) node.scrollTop = 0;
    return;
  }
  const scrollTop = node.scrollTop;
  const previousHeight = node.scrollHeight;
  if (isActivity) {
    renderActivity(text);
    displayedActivity = text;
  } else {
    node.textContent = text;
  }
  node.scrollTop = first || scrollTop < 24 ? 0 : scrollTop + Math.max(0, node.scrollHeight - previousHeight);
}

function showLog(selectedTab) {
  for (const tab of tabs) {
    const selected = tab === selectedTab;
    tab.setAttribute("aria-selected", String(selected));
    tab.tabIndex = selected ? 0 : -1;
    const panel = byID(tab.getAttribute("aria-controls"));
    panel.hidden = !selected;
    if (selected) {
      const output = panel.querySelector(".console-output");
      const pending = pendingLogs.get(output);
      if (pending) {
        pendingLogs.delete(output);
        setLog(output, pending.text, pending.first);
      }
    }
  }
}

for (const [index, tab] of tabs.entries()) {
  tab.addEventListener("click", () => showLog(tab));
  tab.addEventListener("keydown", (event) => {
    let next;
    switch (event.key) {
      case "ArrowLeft": next = (index + tabs.length - 1) % tabs.length; break;
      case "ArrowRight": next = (index + 1) % tabs.length; break;
      case "Home": next = 0; break;
      case "End": next = tabs.length - 1; break;
      default: return;
    }
    event.preventDefault();
    showLog(tabs[next]);
    tabs[next].focus();
  });
}
if (location.hash === "#builds") showLog(byID("builds-tab"));
if (location.hash === "#approvals") approvals.open = true;

function reviewCard(item) {
  const card = document.createElement("details");
  card.id = `review-${item.ID}`;
  card.className = "review-card";
  const body = element("div", "");
  body.className = "review-body";
  const date = new Date(item.Created).toLocaleString();
  const summary = element("summary", "");
  const kind = element("span", item.Kind);
  kind.className = "review-kind";
  const time = element("time", date);
  time.dateTime = item.Created;
  summary.append(element("strong", item.Project), kind, time);
  card.append(summary, body);
  let loaded = false;
  card.addEventListener("toggle", async () => {
    if (!card.open || loaded) return;
    loaded = true;
    body.textContent = "Loading review…";
    try {
      const detail = await request(`/api/reviews/${part(item.ID)}`);
      renderReview(body, detail);
    } catch (error) {
      loaded = false;
      body.textContent = error.message;
    }
  });
  return card;
}

function renderReview(body, detail) {
  const output = element("pre", detail.Text);
  output.tabIndex = 0;
  body.replaceChildren(output);
  const permissions = (detail.Permissions || []).map((permission) => {
    const label = element("label", permission);
    label.className = "permission";
    const checkbox = document.createElement("input");
    checkbox.type = "checkbox";
    label.prepend(checkbox, " ");
    body.append(label);
    return checkbox;
  });
  const confirmation = document.createElement("input");
  if (detail.ConfirmAlways) {
    const label = element("label", "To approve permanently, type always: ");
    label.className = "confirmation";
    confirmation.autocomplete = "off";
    label.append(confirmation);
    body.append(label);
  }
  const controls = document.createElement("div");
  controls.className = "controls review-actions";
  const status = document.createElement("p");
  status.setAttribute("role", "status");
  const choices = [["deny", "Reject"]];
  if (!detail.ApprovalBlocked) {
    if (detail.Kind === "compose") choices.push(["always", "Approve & continue"]);
    else if (detail.Kind === "enable job") choices.push(["always", "Enable (do not run)"]);
    else choices.push(["once", "Approve once"], ["always", "Approve always"]);
  }
  for (const [choice, label] of choices) {
    const button = element("button", label);
    button.className = choice === "deny" ? "reject" : "approve";
    button.addEventListener("click", async () => {
      const checked = (detail.Permissions || []).filter((_, index) => permissions[index].checked);
      if (choice !== "deny" && checked.length !== permissions.length) {
        status.textContent = "Confirm each requested permission.";
        return;
      }
      if (choice === "always" && detail.ConfirmAlways && confirmation.value.trim().toLowerCase() !== "always") {
        status.textContent = "Type always to approve permanently.";
        return;
      }
      for (const control of controls.children) control.disabled = true;
      status.textContent = "Saving decision…";
      try {
        await request(`/api/reviews/${part(detail.ID)}`, {
          method: "POST",
          headers: {"Content-Type": "application/json", "X-StackBridge-Review": "1"},
          body: JSON.stringify({Choice: choice, Confirmation: confirmation.value, Permissions: checked}),
        });
        reviewStatus.textContent = "Decision recorded. StackBridge will apply it.";
        reviewStatus.dataset.state = "saved";
        await refreshReviews();
      } catch (error) {
        status.textContent = error.message;
        for (const control of controls.children) control.disabled = false;
      }
    });
    controls.append(button);
  }
  body.append(controls, status);
}

let reviewsLoading = false;
async function refreshReviews() {
  if (reviewsLoading) return;
  reviewsLoading = true;
  try {
    const items = await request("/api/reviews");
    const ids = new Set(items.map((item) => `review-${item.ID}`));
    for (const [id, notification] of approvalNotifications) {
      if (!ids.has(id)) {
        notification.close();
        approvalNotifications.delete(id);
      }
    }
    for (const card of [...reviews.children]) {
      if (!ids.has(card.id)) card.remove();
    }
    for (const item of items) {
      if (!byID(`review-${item.ID}`)) {
        reviews.append(reviewCard(item));
        approvals.open = true;
      }
    }
    count.textContent = items.length;
    count.dataset.pending = String(items.length > 0);
    document.title = items.length ? `(${items.length} pending) StackBridge` : "StackBridge";
    if (notificationsSupported && Notification.permission === "granted") {
      for (const item of items) {
        const id = `review-${item.ID}`;
        if (approvalNotifications.has(id)) continue;
        try {
          const notification = new Notification("StackBridge: approval needed", {
            body: `${item.Project} · ${item.Kind}`,
            tag: `stackbridge-${id}`,
          });
          approvalNotifications.set(id, notification);
          notification.onclick = () => {
            window.focus();
            approvals.open = true;
            const card = byID(id);
            if (card) {
              card.open = true;
              card.scrollIntoView();
            }
            notification.close();
          };
        } catch {
          // A browser may disallow desktop notifications. The tab count still updates.
          break;
        }
      }
    }
    if (reviewStatus.dataset.state !== "saved") {
      reviewStatus.textContent = items.length ? "" : "No pending approvals.";
      reviewStatus.dataset.state = items.length ? "waiting" : "empty";
    }
  } catch (error) {
    reviewStatus.textContent = error.message;
    reviewStatus.dataset.state = "error";
  } finally {
    reviewsLoading = false;
  }
}

async function loadProjects() {
  const projects = await request("/api/projects");
  for (const name of projects.sort()) {
    project.add(new Option(name, name));
    activityProject.add(new Option(name, name));
  }
}

let buildRefresh = 0;
let buildLoading = false;
let displayedBuild = "";
async function refreshBuilds(force = false) {
  if (buildLoading && !force) return;
  const refresh = ++buildRefresh;
  const selectedProject = project.value;
  const selectedBuild = build.value;
  if (!selectedProject) {
    buildLoading = false;
    buildOutput.removeAttribute("aria-busy");
    build.disabled = true;
    build.replaceChildren(new Option("Latest build", ""));
    setLog(buildOutput, "Select a project to see its build logs.", true);
    return;
  }
  if (force) {
    build.disabled = true;
    buildOutput.setAttribute("aria-busy", "true");
    setLog(buildOutput, "Loading build logs…", true);
  }
  buildLoading = true;
  try {
    const builds = await request(`/api/builds/${part(selectedProject)}`);
    if (refresh !== buildRefresh) return;
    const options = [["Latest build", ""], ...builds.map((record) =>
      [`${new Date(record.Started).toLocaleString()} · ${record.ID}`, record.ID])];
    if (JSON.stringify(options) !== build.dataset.options) {
      build.replaceChildren(...options.map(([label, id]) => new Option(label, id)));
      build.value = builds.some((record) => record.ID === selectedBuild) ? selectedBuild : "";
      build.dataset.options = JSON.stringify(options);
    }
    const id = build.value || builds[0]?.ID;
    const text = id ? await request(`/api/builds/${part(selectedProject)}/${part(id)}`) : "";
    if (refresh !== buildRefresh) return;
    const newestFirst = text.replace(/\r?\n$/, "").split(/\r?\n/).reverse().join("\n");
    setLog(buildOutput, newestFirst || (id ? "Waiting for build output…" : "No builds captured."), displayedBuild !== id);
    displayedBuild = id;
  } catch (error) {
    if (refresh === buildRefresh) setLog(buildOutput, error.message);
  } finally {
    if (refresh === buildRefresh) {
      buildLoading = false;
      build.disabled = build.options.length < 2;
      buildOutput.removeAttribute("aria-busy");
    }
  }
}

project.addEventListener("change", () => {
  build.replaceChildren(new Option("Latest build", ""));
  delete build.dataset.options;
  refreshBuilds(true);
});
build.addEventListener("change", () => refreshBuilds(true));
loadProjects().catch((error) => { buildOutput.textContent = error.message; });

let events;
function connectEvents() {
  events?.close();
  const selectedProject = activityProject.value;
  const stream = new EventSource(selectedProject ? `/api/events?project=${part(selectedProject)}` : "/api/events");
  events = stream;
  let activityLoaded = false;
  stream.onopen = () => {
    connection.textContent = "Connected";
    connection.dataset.state = "ready";
  };
  stream.onerror = () => {
    connection.textContent = "Reconnecting…";
    connection.dataset.state = "offline";
  };
  stream.addEventListener("activity", (event) => {
    if (events !== stream) return;
    const text = JSON.parse(event.data);
    activityOutput.removeAttribute("aria-busy");
    setLog(activityOutput, text || "No recent activity.", !activityLoaded);
    activityLoaded = true;
  });
  stream.addEventListener("refresh", () => {
    refreshReviews();
    if (project.value) refreshBuilds();
  });
}
activityProject.addEventListener("change", () => {
  activityOutput.setAttribute("aria-busy", "true");
  setLog(activityOutput, "Loading activity…", true);
  connectEvents();
});
connectEvents();
