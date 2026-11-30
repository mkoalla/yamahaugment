.PHONY : dev-node node-init
.DEFAULT_GOAL := dev-node # -> just make

# node-data/songs:  the file store (uploads, imports)
# node-data/manual: drop files here; imported into songs/ at startup
# ln -n: replace the existing node/data link instead of following it and
# creating node-data/node-data -> . inside the target (a loop)
node-init:
	@mkdir -p node-data/songs node-data/manual node-data/recordings && \
		{ [ ! -L node-data/node-data ] || rm node-data/node-data; } && \
		ln -srfn node-data node/data && \
		touch node/settings.toml node/programs.toml

dev-node: node-init
	@make -C node/ dev
