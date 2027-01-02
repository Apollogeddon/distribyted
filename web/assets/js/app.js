// Shared by every page, which Go renders: dialogs, the confirm dialog, toasts, the offline
// banner, the Add link form's file dropdown, and the glue between htmx responses and them.
// Pages need no other script.
(function () {
    "use strict";

    var D = window.Distribyted = window.Distribyted || {};

    // D.confirm({title, body, confirmLabel, danger}) resolves true if the user confirms.
    D.confirm = function (opts) {
        opts = opts || {};
        var dialog = document.getElementById("confirm-dialog");
        if (!dialog || typeof dialog.showModal !== "function") {
            return Promise.resolve(window.confirm(opts.body || "Are you sure?"));
        }
        document.getElementById("confirm-title").textContent = opts.title || "Please confirm";
        document.getElementById("confirm-body").textContent = opts.body || "Are you sure?";
        var ok = document.getElementById("confirm-ok");
        ok.textContent = opts.confirmLabel || "Confirm";
        ok.classList.toggle("btn-danger", !!opts.danger);
        ok.classList.toggle("btn-primary", !opts.danger);

        dialog.returnValue = "";
        return new Promise(function (resolve) {
            dialog.addEventListener("close", function () {
                resolve(dialog.returnValue === "ok");
            }, { once: true });
            dialog.showModal();
        });
    };

    // toasts: a message in the corner, read out by screen readers, gone after a few seconds
    function iconFor(name) {
        var tpl = document.getElementById("toast-icons");
        var svg = tpl && tpl.content.querySelector("svg." + name);
        return svg ? svg.cloneNode(true) : document.createElement("span");
    }
    function toast(level, message) {
        var region = document.getElementById("toasts");
        if (!region) return;
        var t = document.createElement("div");
        t.className = "toast toast-" + (level || "info");
        if (level === "error") t.setAttribute("role", "alert");
        var text = document.createElement("span");
        text.textContent = message;
        var close = document.createElement("button");
        close.type = "button";
        close.className = "btn-icon";
        close.setAttribute("aria-label", "Dismiss");
        close.appendChild(iconFor("close"));
        close.addEventListener("click", function () { t.remove(); });
        t.append(iconFor(level === "error" ? "error" : "ok"), text, close);
        region.appendChild(t);
        setTimeout(function () { t.remove(); }, level === "error" ? 8000 : 4000);
    }
    D.toast = toast;

    var offline = {
        show: function () {
            var b = document.getElementById("offline-banner");
            if (b) b.hidden = false;
        },
        hide: function () {
            var b = document.getElementById("offline-banner");
            if (b) b.hidden = true;
        }
    };

    // dialogs open and close from buttons with data-open-dialog="id" and data-close-dialog
    document.addEventListener("click", function (e) {
        var open = e.target.closest("[data-open-dialog]");
        if (open) {
            var d = document.getElementById(open.dataset.openDialog);
            if (d) d.showModal();
            return;
        }
        var close = e.target.closest("[data-close-dialog]");
        if (close) {
            var dlg = close.closest("dialog");
            if (dlg) dlg.close();
        }
    });

    // copy buttons: data-copy names the field whose value they copy
    document.addEventListener("click", function (e) {
        var btn = e.target.closest("[data-copy]");
        if (!btn) return;
        var field = document.getElementById(btn.dataset.copy);
        if (!field) return;
        // for when the browser won't copy, as over plain HTTP: the text to copy by hand
        function show() {
            field.hidden = false;
            field.focus();
            field.select();
        }
        if (!navigator.clipboard) { show(); return; }
        var label = btn.querySelector("span") || btn;
        var name = btn.dataset.name || (btn.dataset.name = label.textContent);
        navigator.clipboard.writeText(field.value).then(function () {
            label.textContent = "Copied";
            setTimeout(function () { label.textContent = name; }, 1500);
        }, show);
    });

    // the Add link form's File field is a combobox: what's typed is searched (htmx fills the
    // menu), arrow keys move through the matches, Enter or a click picks one, and Escape or a
    // click elsewhere closes the menu. Picking fills in the file, and suggests showing it under
    // its own name until another place is typed.
    function comboParts(el) {
        var combo = el && el.closest(".combo");
        if (!combo) return null;
        return { combo: combo, input: combo.querySelector("[role=combobox]"), menu: combo.querySelector(".combo-menu") };
    }
    function comboOptions(c) {
        return Array.prototype.slice.call(c.menu.querySelectorAll("[role=option]"));
    }
    function comboSetActive(c, option) {
        comboOptions(c).forEach(function (o) { o.setAttribute("aria-selected", String(o === option)); });
        if (option) {
            c.input.setAttribute("aria-activedescendant", option.id);
            option.scrollIntoView({ block: "nearest" });
        } else {
            c.input.removeAttribute("aria-activedescendant");
        }
    }
    function comboOpen(c, open) {
        open = open && c.menu.innerHTML.trim() !== "";
        c.menu.hidden = !open;
        c.input.setAttribute("aria-expanded", String(open));
        if (!open) comboSetActive(c, null);
    }
    function comboPick(c, option) {
        var form = c.combo.closest("form");
        var target = form && form.querySelector("[name=target]");
        var p = option.dataset.pickSource;
        c.input.value = p;
        c.menu.innerHTML = "";
        comboOpen(c, false);
        if (!target) return;
        if (!target.value.trim() || target.value === target.dataset.suggested) {
            target.value = "/" + p.split("/").pop();
            target.dataset.suggested = target.value;
        }
        target.focus();
        // the cursor after the leading /, ready for the folder to file it in
        target.setSelectionRange(1, 1);
    }
    document.addEventListener("keydown", function (e) {
        if (!e.target.matches || !e.target.matches(".combo [role=combobox]")) return;
        var c = comboParts(e.target);
        var options = comboOptions(c);
        var active = c.menu.querySelector("[aria-selected=true]");
        var at = options.indexOf(active);
        if (e.key === "ArrowDown" || e.key === "ArrowUp") {
            if (!options.length) return;
            e.preventDefault();
            if (c.menu.hidden) { comboOpen(c, true); at = -1; }
            var next = e.key === "ArrowDown" ? Math.min(at + 1, options.length - 1) : Math.max(at - 1, 0);
            comboSetActive(c, options[next]);
        } else if (e.key === "Enter" && !c.menu.hidden && active) {
            e.preventDefault(); // pick, rather than submit the form
            comboPick(c, active);
        } else if (e.key === "Escape" && !c.menu.hidden) {
            e.preventDefault(); // close the menu, not the dialog
            e.stopPropagation();
            comboOpen(c, false);
        }
    });
    // mousedown keeps the focus in the field, so the menu isn't closed before the click lands
    document.addEventListener("mousedown", function (e) {
        if (e.target.closest(".combo-menu")) e.preventDefault();
    });
    document.addEventListener("click", function (e) {
        var option = e.target.closest(".combo [data-pick-source]");
        if (option) {
            comboPick(comboParts(option), option);
            return;
        }
        document.querySelectorAll(".combo").forEach(function (combo) {
            if (!combo.contains(e.target)) comboOpen(comboParts(combo), false);
        });
    });
    document.addEventListener("focusin", function (e) {
        if (e.target.matches && e.target.matches(".combo [role=combobox]")) {
            comboOpen(comboParts(e.target), true);
            return;
        }
        document.querySelectorAll(".combo").forEach(function (combo) {
            if (!combo.contains(e.target)) comboOpen(comboParts(combo), false);
        });
    });
    document.addEventListener("htmx:afterSwap", function (e) {
        if (!e.target.classList || !e.target.classList.contains("combo-menu")) return;
        var c = comboParts(e.target);
        comboOpen(c, document.activeElement === c.input);
    });

    if (!window.htmx) return;

    // the server doesn't know which details are open, so a refresh would close them
    if (window.Idiomorph) {
        window.Idiomorph.defaults.callbacks.beforeAttributeUpdated = function (name, node) {
            return !(name === "open" && node.tagName === "DETAILS");
        };
    }

    // a refresh on a timer has no event behind it, and waits while data-poll says so: an htmx
    // filter would say it in the markup, but runs as code, which the pages' policy refuses
    document.body.addEventListener("htmx:beforeRequest", function (e) {
        var poll = e.target.dataset.poll;
        if (!poll || e.detail.requestConfig.triggeringEvent) return;
        var dialog = poll === "dialog" && e.target.closest("dialog");
        if (document.hidden ||
            (poll === "undisturbed" && document.querySelector("dialog[open]")) ||
            (dialog && !dialog.open)) e.preventDefault();
    });

    document.body.addEventListener("htmx:confirm", function (e) {
        if (!e.detail.question) return;
        e.preventDefault();
        var elt = e.detail.elt;
        D.confirm({
            title: elt.dataset.confirmTitle,
            body: e.detail.question,
            confirmLabel: elt.dataset.confirmLabel,
            danger: elt.classList.contains("danger")
        }).then(function (yes) {
            if (yes) e.detail.issueRequest(true);
        });
    });

    // events a response names in its HX-Trigger header
    document.body.addEventListener("toast", function (e) {
        toast(e.detail.level, e.detail.message);
    });
    document.body.addEventListener("open-dialog", function (e) {
        var d = document.getElementById(e.detail.value);
        if (d && !d.open) d.showModal();
    });
    document.body.addEventListener("close-dialog", function (e) {
        var d = document.getElementById(e.detail.value);
        if (d && d.open) d.close();
    });

    document.body.addEventListener("htmx:sendError", function () {
        offline.show();
    });
    document.body.addEventListener("htmx:afterRequest", function (e) {
        if (e.detail.xhr && e.detail.xhr.status) offline.hide();
    });
    document.body.addEventListener("htmx:responseError", function (e) {
        var xhr = e.detail.xhr;
        // 401 sends the page to the login form (HX-Redirect); a failed refresh shows the
        // offline banner rather than a toast every two seconds
        if (xhr.status === 401 || e.detail.requestConfig.verb === "get") return;
        var text = (xhr.responseText || "").trim();
        toast("error", text && text.length < 300 && text.charAt(0) !== "<" ? text : "Something went wrong (" + xhr.status + ").");
    });
})();
