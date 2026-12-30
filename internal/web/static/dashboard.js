// Click a slot card to see its details. The dialog is filled from the card
// already on the page (plus its inert <template>), so it needs no request.
(function () {
  var dialog = document.getElementById('slotDialog');
  if (!dialog || !dialog.showModal) return;
  var title = document.getElementById('slotDialogTitle');
  var badge = document.getElementById('slotDialogBadge');
  var body = document.getElementById('slotDialogBody');

  function open(card) {
    title.textContent = card.dataset.slot;
    var state = card.querySelector('.card-head .badge');
    badge.className = state.className;
    badge.textContent = state.textContent;

    body.textContent = '';
    Array.prototype.forEach.call(card.children, function (el) {
      if (el.tagName === 'TEMPLATE') body.appendChild(el.content.cloneNode(true));
      else if (!el.classList.contains('card-head')) body.appendChild(el.cloneNode(true));
    });
    Array.prototype.forEach.call(body.querySelectorAll('details'), function (d) { d.open = true; });

    show('slot', card.dataset.slot);
  }

  // A booking bar of the calendar: its details sit in the <template> next to it.
  function openBooking(bar) {
    title.textContent = bar.closest('tr').querySelector('th.env').textContent;
    badge.className = 'tag hist-' + bar.dataset.status;
    badge.textContent = bar.dataset.status;
    body.textContent = '';
    body.appendChild(bar.nextElementSibling.content.cloneNode(true));
    show('booking', bar.dataset.key);
  }

  // What is open is kept in the URL, so the periodic page refresh reopens it.
  function show(kind, id) {
    dialog.showModal();
    history.replaceState(null, '', '#' + kind + '=' + encodeURIComponent(id));
  }

  document.addEventListener('click', function (e) {
    // The whole coloured cell is the target, not only the name on it.
    var cell = e.target.closest('table.matrix td.booked');
    if (cell) return openBooking(cell.querySelector('.bar'));
    var card = e.target.closest('.card[data-slot]');
    if (!card) return;
    // Links and dropdowns on the card keep doing their own job, and selecting
    // text (e.g. a commit hash) must not open the dialog.
    if (!e.target.closest('.slot-open') &&
        (e.target.closest('a, button, summary, details') || String(window.getSelection()))) return;
    open(card);
  });

  dialog.addEventListener('click', function (e) {
    // A click on the dialog element itself is a click on the backdrop.
    if (e.target === dialog || e.target.closest('[data-close]')) dialog.close();
  });
  // Native Esc handling is not delivered by every embedded browser.
  dialog.addEventListener('keydown', function (e) {
    if (e.key === 'Escape') { e.preventDefault(); dialog.close(); }
  });
  dialog.addEventListener('close', function () {
    history.replaceState(null, '', location.pathname + location.search);
  });

  var wanted = /^#(slot|booking)=(.+)$/.exec(location.hash);
  if (wanted) {
    var isSlot = wanted[1] === 'slot';
    Array.prototype.some.call(document.querySelectorAll(isSlot ? '.card[data-slot]' : '.matrix .bar'), function (el) {
      if (encodeURIComponent(isSlot ? el.dataset.slot : el.dataset.key) !== wanted[2]) return false;
      (isSlot ? open : openBooking)(el);
      return true;
    });
  }
})();
