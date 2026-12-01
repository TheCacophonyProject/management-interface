"use strict";

window.onload = async function () {
  await loadConfig();
};

async function loadConfig() {
  try {
    const data = await fetchConfig();
    console.log(data);

    // Set placeholders and values for windows
    document.querySelector("#input-start-recording").placeholder = data.defaults.windows.StartRecording;
    document.querySelector("#input-stop-recording").placeholder = data.defaults.windows.StopRecording;

    document.querySelector("#input-start-recording").value = data.values.windows.StartRecording;
    document.querySelector("#input-stop-recording").value = data.values.windows.StopRecording;

    // Set placeholders and values for modem
    document.querySelector("#input-initial-on-duration").placeholder = formatDuration(data.defaults.modemd.InitialOnDuration);
    document.querySelector("#input-find-modem-timeout").placeholder = formatDuration(data.defaults.modemd.FindModemTimeout);
    document.querySelector("#input-connection-timeout").placeholder = formatDuration(data.defaults.modemd.ConnectionTimeout);

    document.querySelector("#input-initial-on-duration").value = formatDuration(data.values.modemd.InitialOnDuration);
    document.querySelector("#input-find-modem-timeout").value = formatDuration(data.values.modemd.FindModemTimeout);
    document.querySelector("#input-connection-timeout").value = formatDuration(data.values.modemd.ConnectionTimeout);

    // Set values for thermal motion
    document.querySelector("#input-power-mode").value = getPowerMode(data.values.thermalRecorder);

    // Set values for comms
    document.querySelector("#input-comms-enable").checked = data.values.comms.Enable;
    document.querySelector("#input-comms-trap-default").checked = data.values.comms.TrapEnabledByDefault;
    document.querySelector("#input-comms-bluetooth").checked = data.values.comms.Bluetooth;
    document.querySelector("#input-comms-power-output").value = data.values.comms.PowerOutput;
    document.querySelector("#input-comms-power-up-duration").value = formatDuration(data.values.comms.PowerUpDuration);
    document.querySelector("#input-comms-power-up-duration").placeholder = formatDuration(data.defaults.comms.PowerUpDuration);
    document.querySelector("#input-comms-type-select").value = data.values.comms.CommsOut;
    document.querySelector("#input-comms-trap-species").value = JSON.stringify(data.values.comms.TrapSpecies);
    document.querySelector("#input-comms-trap-duration").value = formatDuration(data.values.comms.TrapDuration);
    document.querySelector("#input-comms-trap-duration").placeholder = formatDuration(data.defaults.comms.TrapDuration);
    document.querySelector("#input-comms-protect-species").value = JSON.stringify(data.values.comms.ProtectSpecies);
    document.querySelector("#input-comms-protect-duration").value = formatDuration(data.values.comms.ProtectDuration);
    document.querySelector("#input-comms-protect-duration").placeholder = formatDuration(data.defaults.comms.ProtectDuration);
    updateThermalMotionMessage(data.values.comms, data.postProcessingComms || []);
    lowPowerComms = data.lowPowerComms || [];
    updatePowerModeState();

  } catch (error) {
    console.error("Error loading config:", error);
    alert("Error loading config");
  }
}

async function saveWindowsConfig() {
  const data = {
    "start-recording": document.querySelector("#input-start-recording").value || undefined,
    "stop-recording": document.querySelector("#input-stop-recording").value || undefined,
  };

  if (await saveConfig("windows", data)) {
    await loadConfig();
  }
}

async function saveModemConfig() {
  const data = {
    "initial-on-duration": document.querySelector("#input-initial-on-duration").value || undefined,
    "find-modem-timeout": document.querySelector("#input-find-modem-timeout").value || undefined,
    "connection-timeout": document.querySelector("#input-connection-timeout").value || undefined,
  };

  if (await saveConfig("modemd", data)) {
    await loadConfig();
  }
}

// Power modes map onto the thermal recorder's low power and instant classify settings.
const powerModes = {
  low: { "use-low-power-mode": true, "instant-classify": false },
  medium: { "use-low-power-mode": true, "instant-classify": true },
  high: { "use-low-power-mode": false, "instant-classify": false },
};

function getPowerMode(thermalRecorder) {
  if (!thermalRecorder.UseLowPowerMode) {
    return "high";
  }
  return thermalRecorder.InstantClassify ? "medium" : "low";
}

// Thermal motion isn't set directly, explain what the comms config has enabled.
function updateThermalMotionMessage(comms, postProcessingComms) {
  const message = document.querySelector("#thermal-motion-message");
  if (!comms.Enable) {
    message.style.display = "none";
    return;
  }
  if (postProcessingComms.includes(comms.CommsOut)) {
    message.textContent = `Tracking, classification and post processing is enabled because of Comms Type ${comms.CommsOut}`;
  } else {
    message.textContent = "Tracking and classification is enabled because trap comms is enabled";
  }
  message.style.display = "";
}

// lowPowerComms comes from /api/config: comms types that work in low power mode.
let lowPowerComms = [];

// Other trap comms types don't work in low power mode, so switch to medium power and stop low power being selected.
function updatePowerModeState() {
  const commsEnabled = document.querySelector("#input-comms-enable").checked;
  const commsOut = document.querySelector("#input-comms-type-select").value;
  const lowPowerBlocked = commsEnabled && !lowPowerComms.includes(commsOut);
  const powerMode = document.querySelector("#input-power-mode");
  if (lowPowerBlocked && powerMode.value === "low") {
    powerMode.value = "medium";
  }
  powerMode.querySelector('option[value="low"]').disabled = lowPowerBlocked;
  document.querySelector("#power-mode-comms-message").style.display = lowPowerBlocked ? "" : "none";
}

async function saveThermalRecorderConfig() {
  const data = powerModes[document.querySelector("#input-power-mode").value];
  if (await saveConfig("thermal-recorder", data)) {
    await loadConfig();
  }
}

async function saveCommsConfig() {

  try {
    var protectSpecies = JSON.parse(document.querySelector("#input-comms-protect-species").value) || undefined;
    console.log("protectSpecies", protectSpecies);
    var trapSpecies = JSON.parse(document.querySelector("#input-comms-trap-species").value) || undefined;
    console.log("TrapSpecies", trapSpecies);
  } catch (error) {
    console.error("Error parsing JSON:", error);
    alert("Error parsing JSON for trap or protect species");
    return;
  }

  const data = {
    "enable": document.querySelector("#input-comms-enable").checked,
    "trap-enabled-by-default": document.querySelector("#input-comms-trap-default").checked,
    "comms-out": document.querySelector("#input-comms-type-select").value || undefined,
    "bluetooth": document.querySelector("#input-comms-bluetooth").checked,
    "power-output": document.querySelector("#input-comms-power-output").value || undefined,
    "power-up-duration": document.querySelector("#input-comms-power-up-duration").value || undefined,
    "trap-species": trapSpecies,
    "trap-duration": document.querySelector("#input-comms-trap-duration").value || undefined,
    "protect-species": protectSpecies,
    "protect-duration": document.querySelector("#input-comms-protect-duration").value || undefined,
  };

  if (await saveConfig("comms", data)) {
    await loadConfig();
  }
}
