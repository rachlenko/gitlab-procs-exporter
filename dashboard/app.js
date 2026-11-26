// Global variables
let activeProcessId = null;
let activeProcessName = "";
let processMap = {}; // pid -> processData
let chartInstances = {};
let updateIntervalId = null;

// Start background refreshing
document.addEventListener("DOMContentLoaded", () => {
    fetchProcesses();
    setInterval(fetchProcesses, 10000); // refresh list every 10 seconds

    // Search setup
    document.getElementById("proc-search").addEventListener("input", filterProcessList);
    document.getElementById("env-filter").addEventListener("input", filterEnvTable);
});

// Fetch processes list
async function fetchProcesses() {
    try {
        const response = await fetch("/api/processes");
        const processes = await response.json();
        
        // Sort active first, then by name
        processes.sort((a, b) => b.is_active - a.is_active || a.name.localeCompare(b.name));
        
        renderProcessList(processes);

        // If currently viewing a process, refresh its dashboard details too
        if (activeProcessId) {
            refreshDashboardData();
        }
    } catch (error) {
        console.error("Error fetching process listing:", error);
    }
}

// Render Sidebar process items
function renderProcessList(processes) {
    const container = document.getElementById("process-list-container");
    const searchQuery = document.getElementById("proc-search").value.toLowerCase();
    
    container.innerHTML = "";

    processes.forEach(p => {
        // Keep mapping for references
        processMap[p.pid] = p;

        // Match against search query
        if (searchQuery && !p.name.toLowerCase().includes(searchQuery) && !p.pid.toString().includes(searchQuery)) {
            return;
        }

        const item = document.createElement("div");
        item.className = `process-item ${activeProcessId === p.pid ? 'active-item' : ''}`;
        item.onclick = () => selectProcess(p.pid, p.name);

        const statusClass = p.is_active ? 'badge-active' : 'badge-inactive';
        const statusText = p.is_active ? 'ACTIVE' : 'EXITED';

        const info = document.createElement("div");
        info.className = "proc-info";
        const nameEl = document.createElement("span");
        nameEl.className = "proc-name";
        nameEl.setAttribute("title", String(p.name));
        nameEl.textContent = String(p.name);
        const pidEl = document.createElement("span");
        pidEl.className = "proc-pid";
        pidEl.textContent = `PID: ${Number(p.pid)}`;
        info.appendChild(nameEl);
        info.appendChild(pidEl);
        const badge = document.createElement("span");
        badge.className = `proc-badge ${statusClass}`;
        badge.textContent = statusText;
        item.appendChild(info);
        item.appendChild(badge);
        container.appendChild(item);
    });

    if (container.children.length === 0) {
        container.innerHTML = `<div style="text-align: center; padding-top: 40px; color: var(--text-secondary); font-size: 0.85rem;">No processes matched.</div>`;
    }
}

// Filter Sidebar listing locally on key up
function filterProcessList() {
    const list = Object.values(processMap);
    renderProcessList(list);
}

// Select process and open dashboard
function selectProcess(pid, name) {
    activeProcessId = pid;
    activeProcessName = name;

    // Highlight selected item in sidebar
    document.querySelectorAll(".process-item").forEach(el => el.classList.remove("active-item"));
    const items = document.querySelectorAll(".process-item");
    for (let item of items) {
        if (item.querySelector(".proc-pid").textContent.includes(pid.toString())) {
            item.classList.add("active-item");
            break;
        }
    }

    // Show dashboard, hide empty panel
    document.getElementById("welcome-panel").style.display = "none";
    document.getElementById("dashboard-panel").style.display = "flex";

    // Initialize charts or reset
    initCharts();

    // Fetch and render dashboard
    refreshDashboardData();

    // Clear environment variable filter input
    document.getElementById("env-filter").value = "";
}

// Refresh dynamic values on the dashboard
async function refreshDashboardData() {
    if (!activeProcessId) return;

    try {
        const response = await fetch(`/api/history?pid=${activeProcessId}`);
        const historyMap = await response.json();
        
        // Find matching timeline
        let key = Object.keys(historyMap)[0];
        let samples = historyMap[key];

        if (!samples || samples.length === 0) {
            console.warn(`No samples returned for process ${activeProcessId}`);
            return;
        }

        // Latest state
        let latest = samples[samples.length - 1];

        // Update UI Headers & Labels
        document.getElementById("active-title").textContent = latest.name;
        document.getElementById("active-subtitle").textContent = `PID: ${latest.pid} | Start Time: ${new Date(latest.create_time).toLocaleTimeString()}`;
        
        const statusBadge = document.getElementById("active-status-badge");
        statusBadge.textContent = latest.is_active ? "ACTIVE" : "EXITED";
        statusBadge.className = `proc-badge ${latest.is_active ? 'badge-active' : 'badge-inactive'}`;

        // Update Overview Cards
        document.getElementById("stat-cpu").textContent = `${latest.cpu_usage.toFixed(1)}%`;
        document.getElementById("stat-rss").textContent = formatBytes(latest.memory_rss);
        document.getElementById("stat-vms").textContent = formatBytes(latest.memory_vms);
        
        // Calculate instant I/O throughput if multiple samples
        let ioRateText = "0 B/s";
        if (samples.length > 1) {
            let s1 = samples[samples.length - 2];
            let s2 = samples[samples.length - 1];
            let dt = (new Date(s2.timestamp) - new Date(s1.timestamp)) / 1000.0;
            if (dt > 0) {
                let bytes = (s2.io_read_bytes - s1.io_read_bytes) + (s2.io_write_bytes - s1.io_write_bytes);
                ioRateText = `${formatBytes(bytes / dt)}/s`;
            }
        }
        document.getElementById("stat-io").textContent = ioRateText;

        // Update Command Line Output
        document.getElementById("cmdline-output").textContent = latest.cmdline || "[None]";

        // Populate Env Table
        renderEnvTable(latest.environ);

        // Update charts with full historical data
        updateCharts(samples);

        // Update Timestamp
        document.getElementById("last-updated-text").textContent = `Refreshed ${new Date().toLocaleTimeString()}`;

    } catch (err) {
        console.error("Error refreshing dashboard stats:", err);
    }
}

// Render Environment Variables Table
function renderEnvTable(environ) {
    const body = document.getElementById("env-table-body");
    body.innerHTML = "";

    if (!environ || Object.keys(environ).length === 0) {
        body.innerHTML = `<tr><td colspan="2" style="text-align: center; color: var(--text-secondary);">No environment variables accessible (requires root permissions).</td></tr>`;
        return;
    }

    // Sort keys alphabetically
    const sortedKeys = Object.keys(environ).sort();

    sortedKeys.forEach(k => {
        const val = environ[k];
        const tr = document.createElement("tr");

        const isRedacted = typeof val === "string" && val.includes("[REDACTED]");
        const valueHTML = isRedacted 
            ? `<span class="env-redacted">[REDACTED / SECRET]</span>` 
            : `<span class="env-val">${escapeHTML(val)}</span>`;

        tr.innerHTML = `
            <td class="env-key">${escapeHTML(k)}</td>
            <td>${valueHTML}</td>
        `;
        body.appendChild(tr);
    });
}

// Filter Environment Variables Table
function filterEnvTable() {
    const filter = document.getElementById("env-filter").value.toLowerCase();
    const rows = document.getElementById("env-table-body").getElementsByTagName("tr");

    for (let row of rows) {
        const keyCell = row.getElementsByTagName("td")[0];
        const valCell = row.getElementsByTagName("td")[1];
        if (keyCell && valCell) {
            const txtValue = keyCell.textContent || keyCell.innerText;
            const valText = valCell.textContent || valCell.innerText;
            if (txtValue.toLowerCase().indexOf(filter) > -1 || valText.toLowerCase().indexOf(filter) > -1) {
                row.style.display = "";
            } else {
                row.style.display = "none";
            }
        }
    }
}

// Chart Initialization
function initCharts() {
    // Destroy existing charts to reload fresh dimensions and datasets
    if (chartInstances.cpu) chartInstances.cpu.destroy();
    if (chartInstances.mem) chartInstances.mem.destroy();
    if (chartInstances.io) chartInstances.io.destroy();

    const chartConfig = (label, color) => ({
        type: 'line',
        data: {
            labels: [],
            datasets: [{
                label: label,
                data: [],
                borderColor: color,
                backgroundColor: color + '15',
                borderWidth: 2,
                tension: 0.3,
                fill: true,
                pointRadius: 1,
                pointHoverRadius: 5
            }]
        },
        options: {
            responsive: true,
            maintainAspectRatio: false,
            plugins: {
                legend: { display: false }
            },
            scales: {
                x: {
                    grid: { display: false },
                    ticks: {
                        color: '#6b7280',
                        font: { size: 9 },
                        maxTicksLimit: 6
                    }
                },
                y: {
                    grid: { color: 'rgba(255, 255, 255, 0.05)' },
                    ticks: {
                        color: '#6b7280',
                        font: { size: 9 }
                    }
                }
            }
        }
    });

    chartInstances.cpu = new Chart(document.getElementById("cpu-chart").getContext("2d"), chartConfig("CPU Usage (%)", "#6366f1"));
    chartInstances.mem = new Chart(document.getElementById("mem-chart").getContext("2d"), chartConfig("Memory RSS (MB)", "#14b8a6"));
    chartInstances.io = new Chart(document.getElementById("io-chart").getContext("2d"), chartConfig("I/O Read (MB)", "#f43f5e"));
}

// Update Chart Datasets
function updateCharts(samples) {
    const timeLabels = samples.map(s => new Date(s.timestamp).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit' }));
    
    // CPU Data
    chartInstances.cpu.data.labels = timeLabels;
    chartInstances.cpu.data.datasets[0].data = samples.map(s => s.cpu_usage);
    chartInstances.cpu.update("none"); // none for fast updates without animation jumps

    // Memory RSS (MB)
    chartInstances.mem.data.labels = timeLabels;
    chartInstances.mem.data.datasets[0].data = samples.map(s => s.memory_rss / (1024 * 1024));
    chartInstances.mem.update("none");

    // I/O read + write rate values (MB)
    chartInstances.io.data.labels = timeLabels;
    chartInstances.io.data.datasets[0].data = samples.map(s => (s.io_read_bytes + s.io_write_bytes) / (1024 * 1024));
    chartInstances.io.update("none");
}

// Byte formatting utility
function formatBytes(bytes, decimals = 2) {
    if (bytes === 0) return '0 Bytes';
    const k = 1024;
    const dm = decimals < 0 ? 0 : decimals;
    const sizes = ['Bytes', 'KB', 'MB', 'GB', 'TB'];
    const i = Math.floor(Math.log(bytes) / Math.log(k));
    return parseFloat((bytes / Math.pow(k, i)).toFixed(dm)) + ' ' + sizes[i];
}

// HTML escaping utility
function escapeHTML(value) {
    return String(value === null || value === undefined ? "" : value)
        .replace(/&/g, "&amp;")
        .replace(/</g, "&lt;")
        .replace(/>/g, "&gt;")
        .replace(/"/g, "&quot;")
        .replace(/'/g, "&#039;");
}
