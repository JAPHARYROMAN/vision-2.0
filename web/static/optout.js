// Domain opt-out page. Server data is shown with textContent only.
"use strict";

const form = document.getElementById("request-form");
const steps = document.getElementById("steps");
const result = document.getElementById("result");
let currentDomain = "";

async function post(path, body) {
  const res = await fetch(path, {
    method: "POST",
    headers: { "Content-Type": "application/json", Accept: "application/json" },
    body: JSON.stringify(body),
  });
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error || `Request failed (${res.status})`);
  return data;
}

function set(id, text) {
  document.getElementById(id).textContent = text;
}

form.addEventListener("submit", async (e) => {
  e.preventDefault();
  result.textContent = "";
  try {
    const p = await post("/api/v1/optout", {
      domain: document.getElementById("domain").value,
      reason: document.getElementById("reason").value,
    });
    currentDomain = p.domain;
    if (p.verified) {
      steps.hidden = true;
      result.textContent = `${p.domain} is already opted out.`;
      return;
    }
    set("steps-domain", p.domain);
    set("dns-name", p.dnsName);
    set("dns-value", p.dnsValue);
    set("file-url", p.fileUrl);
    set("file-content", p.fileContent);
    steps.hidden = false;
  } catch (err) {
    result.textContent = err.message;
  }
});

document.getElementById("verify").addEventListener("click", async () => {
  result.textContent = "Checking the DNS record and the file on your site. This can take up to 15 seconds.";
  try {
    const out = await post("/api/v1/optout/verify", { domain: currentDomain });
    if (!out.verified) {
      result.textContent = "Not verified yet. DNS changes can take a while to appear; try again later.";
      return;
    }
    steps.hidden = true;
    result.textContent = `Verified by ${out.method === "DNS_TXT" ? "DNS record" : "file"}. ` +
      `${out.domain} is opted out, and ${out.routesPurged} indexed page(s) were removed.`;
  } catch (err) {
    result.textContent = err.message;
  }
});
