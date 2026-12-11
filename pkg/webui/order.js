for (const form of document.querySelectorAll("form")) {
  const save = form.querySelector('button[value="save"]');
  if (!save) continue;

  const list = form.querySelector("ol");
  const order = () => Array.from(list.querySelectorAll('input[name="group"]'), input => input.value);
  const initialOrder = order().join(",");
  function updateButtons() {
    for (const row of list.children) {
      row.querySelector('[data-move="up"]').disabled = !row.previousElementSibling;
      row.querySelector('[data-move="down"]').disabled = !row.nextElementSibling;
    }
    save.disabled = order().join(",") === initialOrder;
  }

  form.addEventListener("click", event => {
    const button = event.target.closest("button[data-move]");
    if (!button) return;

    const row = button.closest("li");
    if (button.dataset.move === "up") {
      list.insertBefore(row, row.previousElementSibling);
    } else {
      list.insertBefore(row.nextElementSibling, row);
    }
    updateButtons();
    const other = button.dataset.move === "up" ? "down" : "up";
    (button.disabled ? row.querySelector(`[data-move="${other}"]`) : button).focus();
  });
  updateButtons();
}
