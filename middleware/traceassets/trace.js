
window.TgDebug = window.TgDebug || {
	toggle: function() {
		var container = document.getElementById('tg-bar-container');
		var toggle = document.getElementById('tg-bar-toggle');
		if (!container || !toggle) {
			return;
		}
		if (container.style.display === 'flex') {
			container.style.display = 'none';
			toggle.style.display = 'block';
			toggle.setAttribute('aria-expanded', 'false');
		} else {
			container.style.display = 'flex';
			toggle.style.display = 'none';
			toggle.setAttribute('aria-expanded', 'true');
		}
	},
	tab: function(el, name) {
		if (!el || el.classList.contains('tg-tab-close') || el.classList.contains('tg-tab-logo')) {
			return;
		}

		var tabs = document.querySelectorAll('.tg-tab');
		tabs.forEach(function(tab) { tab.classList.remove('active'); });
		el.classList.add('active');

		var panels = document.querySelectorAll('.tg-panel');
		panels.forEach(function(panel) { panel.classList.remove('active'); });

		var panel = document.getElementById('tg-panel-' + name);
		if (panel) {
			panel.classList.add('active');
		}
	}
};
(function() {
	var bar = document.getElementById('tg-debug-bar');
	function bindAction(element, action) {
		element.addEventListener('click', action);
		element.addEventListener('keydown', function(event) {
			if (event.key === 'Enter' || event.key === ' ') {
				event.preventDefault();
				action();
			}
		});
	}
	if (bar) {
		bar.querySelectorAll('[data-tg-action="toggle"]').forEach(function(element) {
			bindAction(element, function() { window.TgDebug.toggle(); });
		});
		bar.querySelectorAll('[data-tg-panel]').forEach(function(element) {
			bindAction(element, function() { window.TgDebug.tab(element, element.getAttribute('data-tg-panel')); });
		});
	}
	var data = document.getElementById('tg-trace-data');
	if (data) {
		try {
			var info = JSON.parse(data.textContent);
			console.group('ThinkGo Trace');
			console.log(info);
			console.groupEnd();
		} catch (error) {
			console.warn('ThinkGo Trace data could not be decoded');
		}
	}
})();
