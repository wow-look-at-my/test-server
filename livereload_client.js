(function () {
	try {
		var es = new EventSource("/__livereload");
		es.onmessage = function (e) {
			es.close();
			try {
				var msg = JSON.parse(e.data);
				if (msg && msg.changes) {
					for (var i = 0; i < msg.changes.length; i++) {
						var c = msg.changes[i];
						console.log("livereload: " + c.op + " " + c.path);
					}
				}
			} catch (err) {
			}
			location.reload();
		};
		es.onerror = function () {
		};
	} catch (e) {
		console.warn("livereload: " + e);
	}
})();
