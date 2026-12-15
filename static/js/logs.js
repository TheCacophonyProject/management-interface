"use strict";

const authHeaders = new Headers();
authHeaders.append("Authorization", "Basic YWRtaW46ZmVhdGhlcnM=");

window.onload = function () {
  // The page is in an iframe when it is shown inside the Sidekick app, which can't save
  // downloads, so offer a link to open the page in the phone's browser.
  if (window.self !== window.top) {
    $("#open-in-browser-link").attr("href", window.location.href);
    $("#open-in-browser").show();
  }
  $(".log-btn").on("click", function () {
    downloadLogs($(this).data("hours"));
  });
};

async function downloadLogs(hours) {
  $(".log-btn").attr("disabled", true);
  $("#status").removeClass("text-danger");
  setPreparingStatus(0);
  const started = Date.now();
  const timer = setInterval(function () {
    setPreparingStatus(Math.round((Date.now() - started) / 1000));
  }, 1000);

  try {
    const res = await fetch("/api/download-logs?hours=" + hours, {
      headers: authHeaders,
    });
    if (!res.ok) {
      throw new Error(await res.text());
    }
    saveFile(await res.blob(), "logs-last-" + hours + "-hours.log.gz");

    $("#status").text("Logs downloaded.");
  } catch (err) {
    console.log("error downloading logs", err);
    $("#status")
      .addClass("text-danger")
      .text("Failed to download logs: " + err.message);
  } finally {
    clearInterval(timer);
    $(".log-btn").attr("disabled", false);
  }
}

function setPreparingStatus(seconds) {
  const elapsed = seconds > 0 ? " " + seconds + "s" : "";
  $("#status").text("Preparing logs for download..." + elapsed);
}

function saveFile(blob, filename) {
  const url = URL.createObjectURL(blob);
  const link = document.createElement("a");
  link.href = url;
  link.download = filename;
  document.body.appendChild(link);
  link.click();
  link.remove();
  URL.revokeObjectURL(url);
}
