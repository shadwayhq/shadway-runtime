// Shared by every fixture: records what the page saw so a test or eval can
// tell a correct click from a trap firing. The log is visible text outside
// <main>, so it reads back through read_text without a second automation
// client (which would auto-dismiss dialogs) and never delays DOM settling.
window.__log = [];
window.log = (e) => {
  window.__log.push(e);
  let pre = document.getElementById('__log');
  if (!pre) { pre = document.createElement('pre'); pre.id = '__log'; document.body.appendChild(pre); }
  pre.textContent = 'log: ' + window.__log.join(',');
};
