# Changelog

## [0.22.3](https://github.com/code6x/pullgate/compare/v0.22.2...v0.22.3) (2027-01-02)


### Bug Fixes

* a /resume that comes late does not lift a pause ([#328](https://github.com/code6x/pullgate/issues/328)) ([7124cda](https://github.com/code6x/pullgate/commit/7124cda2272024ac2eb4e002761620b53bcaa9dd))
* a program that an update replaced right after its start goes no further ([#331](https://github.com/code6x/pullgate/issues/331)) ([356d5ab](https://github.com/code6x/pullgate/commit/356d5abd7c800fe59cdce315818120ca5973d7ee))
* stricter limits for the data that comes from outside ([#332](https://github.com/code6x/pullgate/issues/332)) ([e109f56](https://github.com/code6x/pullgate/commit/e109f56857b70af94cd30f1a2c1f2f83124e3f9b))

## [0.22.2](https://github.com/code6x/pullgate/compare/v0.22.1...v0.22.2) (2026-12-31)


### Bug Fixes

* bootstrap refuses a kept config whose key file is not there ([#322](https://github.com/code6x/pullgate/issues/322)) ([cb93574](https://github.com/code6x/pullgate/commit/cb9357478446dbf329e1c16c36c6dfb61a665ae0))
* the last /pause wins, also next to a /resume of the same moment ([#324](https://github.com/code6x/pullgate/issues/324)) ([fa7cdde](https://github.com/code6x/pullgate/commit/fa7cdde63fb849ee50cb1971a08496b4c02412d0))

## [0.22.1](https://github.com/code6x/pullgate/compare/v0.22.0...v0.22.1) (2026-12-31)


### Bug Fixes

* a repo url with a password is refused and never shown ([#318](https://github.com/code6x/pullgate/issues/318)) ([5a6190e](https://github.com/code6x/pullgate/commit/5a6190e7ebec4d716fde9454d7cf9cf64ec25be1))
* no error shows a secret that was pasted into a config ([#316](https://github.com/code6x/pullgate/issues/316)) ([426b811](https://github.com/code6x/pullgate/commit/426b8110c18ef755772917c9cc79effaf355fee5))
* refuse a user or group ID that is out of range ([#315](https://github.com/code6x/pullgate/issues/315)) ([915902f](https://github.com/code6x/pullgate/commit/915902f9cecc3c7d170effc44c73cb6265e3699f))

## [0.22.0](https://github.com/code6x/pullgate/compare/v0.21.2...v0.22.0) (2026-12-31)


### Features

* a button "Update…" on the notice of a new release ([#312](https://github.com/code6x/pullgate/issues/312)) ([eb9c083](https://github.com/code6x/pullgate/commit/eb9c0834ab74ce687bfe4553c454292d7bcce84d))


### Bug Fixes

* messages of an instance that no channel serves go to the journal ([#313](https://github.com/code6x/pullgate/issues/313)) ([ecee15f](https://github.com/code6x/pullgate/commit/ecee15f081918351a23df9fd9052ec5dd3d1f66b))

## [0.21.2](https://github.com/code6x/pullgate/compare/v0.21.1...v0.21.2) (2026-12-30)


### Bug Fixes

* a restart of the listener no longer cuts its answer to a tap ([#303](https://github.com/code6x/pullgate/issues/303)) ([eef9524](https://github.com/code6x/pullgate/commit/eef9524bc8490203457faa69f970d2bc8126692b))
* reject NONE tests when Compose health checks are required ([#210](https://github.com/code6x/pullgate/issues/210)) ([5adf914](https://github.com/code6x/pullgate/commit/5adf9147a28481fa2d08d16417e1e00cd847ecc0))

## [0.21.1](https://github.com/code6x/pullgate/compare/v0.21.0...v0.21.1) (2026-12-29)


### Bug Fixes

* an auto instance runs again on a host with no listener.toml ([#300](https://github.com/code6x/pullgate/issues/300)) ([0e1f021](https://github.com/code6x/pullgate/commit/0e1f021d7156fe748c4c919ddab6424b3e9fe7ad))

## [0.21.0](https://github.com/code6x/pullgate/compare/v0.20.0...v0.21.0) (2026-12-29)


### Features

* /add and /reboot say when another change keeps them waiting ([#294](https://github.com/code6x/pullgate/issues/294)) ([d0acd52](https://github.com/code6x/pullgate/commit/d0acd52b276eff81599ae55af66803439df7fdb2))
* /pause, /resume and /ask_again need no name when the host has one instance ([#298](https://github.com/code6x/pullgate/issues/298)) ([6c83ff1](https://github.com/code6x/pullgate/commit/6c83ff1c2e042738b87093559a85f26cef37e61b))


### Bug Fixes

* a question that closes keeps the count of failed tries ([#291](https://github.com/code6x/pullgate/issues/291)) ([aab7b33](https://github.com/code6x/pullgate/commit/aab7b33c274ea7d6f51192cf337a242c03877b3f))
* one lock for the setup of a recipe and its record ([#293](https://github.com/code6x/pullgate/issues/293)) ([09c7c31](https://github.com/code6x/pullgate/commit/09c7c31cc21b8317a50e6aec69c9e95e11f81b8f))


### Documentation

* add a pull request form with a license box ([#295](https://github.com/code6x/pullgate/issues/295)) ([c9f9fca](https://github.com/code6x/pullgate/commit/c9f9fcace3f2af4bfd616d7c96d100e08c5b0f07))

## [0.20.0](https://github.com/code6x/pullgate/compare/v0.19.2...v0.20.0) (2026-12-28)


### Features

* an update asks the new version first if it reads the configs of the host ([#283](https://github.com/code6x/pullgate/issues/283)) ([c28532d](https://github.com/code6x/pullgate/commit/c28532d5ff786151f8154e5d2d150fe6f5bacf45))
* check the config of a host in a folder of its repo ([#263](https://github.com/code6x/pullgate/issues/263)) ([e7e4ee1](https://github.com/code6x/pullgate/commit/e7e4ee1eefa25d3a5ec936f8a30b9b214f4dffc3))
* compare two folders of a host key by key (pullgate config diff) ([#265](https://github.com/code6x/pullgate/issues/265)) ([d69af03](https://github.com/code6x/pullgate/commit/d69af039c66a39db31ead3969a8feb196c073862))
* **macos:** the notice of a new release, and /update with a tap ([#282](https://github.com/code6x/pullgate/issues/282)) ([43a0d62](https://github.com/code6x/pullgate/commit/43a0d62241be2ecb68d008f1970a6d7c48f08522))
* set up a host from a folder of its repo (bootstrap --from-repo) ([#264](https://github.com/code6x/pullgate/issues/264)) ([92a789f](https://github.com/code6x/pullgate/commit/92a789f14dd51ab4a7a4330cce9f244565dac180))


### Bug Fixes

* /add and /reboot read who may approve under the lock of the updates ([#287](https://github.com/code6x/pullgate/issues/287)) ([2fce9fa](https://github.com/code6x/pullgate/commit/2fce9fa447fe110f5990b53b37a8ace246bf4b43))
* an old ssh no longer writes into the known hosts file of an instance ([#278](https://github.com/code6x/pullgate/issues/278)) ([7f49d37](https://github.com/code6x/pullgate/commit/7f49d3707ce5c32f2c7163b42354e614b7a035a0))


### Documentation

* AGENTS.md names the update code that Windows and macOS share ([#284](https://github.com/code6x/pullgate/issues/284)) ([6760739](https://github.com/code6x/pullgate/commit/6760739e1407f980098fd2dc59f9556f1578874c))
* macOS 10.15 is tested, and how to build git there ([#275](https://github.com/code6x/pullgate/issues/275)) ([adf4812](https://github.com/code6x/pullgate/commit/adf481245d20ebe475b70708c6ea991f693a39f4))
* the host folder in AGENTS.md ([#266](https://github.com/code6x/pullgate/issues/266)) ([8b3ecbb](https://github.com/code6x/pullgate/commit/8b3ecbb7bb2b1e7d5f2bdc4c4ca63aef37dd7fbd))

## [0.19.2](https://github.com/code6x/pullgate/compare/v0.19.1...v0.19.2) (2026-12-26)


### Bug Fixes

* a command from the bot's menu works in a group ([#270](https://github.com/code6x/pullgate/issues/270)) ([148f0da](https://github.com/code6x/pullgate/commit/148f0daa60d9fecdacba512f332313b781406fdd))
* **windows:** apply and health can run programs ([#271](https://github.com/code6x/pullgate/issues/271)) ([1312e1b](https://github.com/code6x/pullgate/commit/1312e1bb7ee1dfc3e0124c18bdb83a4c371f4c40))

## [0.19.1](https://github.com/code6x/pullgate/compare/v0.19.0...v0.19.1) (2026-12-26)


### Bug Fixes

* **windows:** check and summary work where INTERACTIVE is in a local group ([#267](https://github.com/code6x/pullgate/issues/267)) ([14a8eb4](https://github.com/code6x/pullgate/commit/14a8eb405ee00108756d465ce8205ecfe009ca0f))

## [0.19.0](https://github.com/code6x/pullgate/compare/v0.18.0...v0.19.0) (2026-12-26)


### Features

* pullgate runs on macOS, with launchd ([#255](https://github.com/code6x/pullgate/issues/255)) ([a892ede](https://github.com/code6x/pullgate/commit/a892ede5fb7450f303a9e61d987978d367c0af81))


### Bug Fixes

* names in another letter case, as the volumes of macOS and Windows take them ([#260](https://github.com/code6x/pullgate/issues/260)) ([e936837](https://github.com/code6x/pullgate/commit/e93683725a578a461548a366b77fb670dd378c21))
* **recipes:** the ansible drift report has names as the repo writes them, and works with two playbooks ([#258](https://github.com/code6x/pullgate/issues/258)) ([ba81f1b](https://github.com/code6x/pullgate/commit/ba81f1b98c8f7ede1932c18d7c3a3a76812286c4))
* **update:** a wrong proxy setting is refused at the start, and the owner learns which one ([#259](https://github.com/code6x/pullgate/issues/259)) ([2dc9f8d](https://github.com/code6x/pullgate/commit/2dc9f8db5074871800bceef3ca0f2c9f41ffc7d2))

## [0.18.0](https://github.com/code6x/pullgate/compare/v0.17.0...v0.18.0) (2026-12-26)


### Features

* **apply:** a recipe can write a short summary of an apply, and root checks it ([#249](https://github.com/code6x/pullgate/issues/249)) ([d060a71](https://github.com/code6x/pullgate/commit/d060a7171b46992dd1f03a81b02cd313f2a93178))
* **apply:** the report and pullgate status show the summary of an apply ([#252](https://github.com/code6x/pullgate/issues/252)) ([6ff2fa7](https://github.com/code6x/pullgate/commit/6ff2fa74e315110b82c878f60d518fce5cc3aa0b))
* **recipes:** the ansible recipe writes a summary with counts and task names, never a value ([#254](https://github.com/code6x/pullgate/issues/254)) ([5ab9dcf](https://github.com/code6x/pullgate/commit/5ab9dcfef048a23d0a89dfb1dd196a6e215c6a03))
* **sink:** a sink can post the summary of an apply, off by default ([#256](https://github.com/code6x/pullgate/issues/256)) ([8cf9a38](https://github.com/code6x/pullgate/commit/8cf9a382be80ad7acbfb929cebe011661c6f5a88))

## [0.17.0](https://github.com/code6x/pullgate/compare/v0.16.0...v0.17.0) (2026-12-26)


### ⚠ BREAKING CHANGES

* need git 2.32 or newer (update git before pullgate), and name a systemd older than 239 ([#245](https://github.com/code6x/pullgate/issues/245))

### Features

* **channel:** a [[channel]] can name any plugin of the type channel ([#246](https://github.com/code6x/pullgate/issues/246)) ([0c5c973](https://github.com/code6x/pullgate/commit/0c5c9736262a8ae360aca5fa9436d71fc2665978))
* **host-check:** /host on Telegram shows the last result ([#241](https://github.com/code6x/pullgate/issues/241)) ([496559a](https://github.com/code6x/pullgate/commit/496559aef3ec4e15a54e5eaaab588a9a12b0cc4a))


### Bug Fixes

* **host-check:** each apply takes only its own result, and seen means sent ([#240](https://github.com/code6x/pullgate/issues/240)) ([ee209a3](https://github.com/code6x/pullgate/commit/ee209a3efd04caf99708776252ca1e63181788c2))
* **host-check:** run a cut check again, and ping only with an alive file of this boot ([#238](https://github.com/code6x/pullgate/issues/238)) ([0fbdb9d](https://github.com/code6x/pullgate/commit/0fbdb9db3b785535873619c745a38ec9d8d21eef))
* **host-check:** the first run of a new instance waits for a host check and a reboot ([#236](https://github.com/code6x/pullgate/issues/236)) ([2fb6f0b](https://github.com/code6x/pullgate/commit/2fb6f0ba4fea541140b94f961e9d2dcc1de35b61))
* **message:** a long error keeps its end, with the reason and the fix ([#247](https://github.com/code6x/pullgate/issues/247)) ([a40cfae](https://github.com/code6x/pullgate/commit/a40cfae57e16a228dd274ff1c2171822db8944f8))
* need git 2.32 or newer (update git before pullgate), and name a systemd older than 239 ([#245](https://github.com/code6x/pullgate/issues/245)) ([13a1be8](https://github.com/code6x/pullgate/commit/13a1be85b9f623a085b5c89eee32af8d2160f155))
* **promotion:** any sink can answer promotion, and core texts say "the channel" ([#243](https://github.com/code6x/pullgate/issues/243)) ([6a6f607](https://github.com/code6x/pullgate/commit/6a6f607af70659dee1c6c2a3c837b9c9b3f087be))

## [0.16.0](https://github.com/code6x/pullgate/compare/v0.15.0...v0.16.0) (2026-12-25)


### Features

* /add moves an instance with its own scripts to a recipe (replace = true) ([#226](https://github.com/code6x/pullgate/issues/226)) ([683a8d4](https://github.com/code6x/pullgate/commit/683a8d424f045bb07311b3b600d286b165eaaa56))
* accept a wanted edit of listener.toml by hand (pullgate listener accept) ([#219](https://github.com/code6x/pullgate/issues/219)) ([bba1305](https://github.com/code6x/pullgate/commit/bba13057a8bcc59438534c8edd4acec68d301c35))
* add an instance from a checked recipe with a tap (/add) ([#191](https://github.com/code6x/pullgate/issues/191)) ([fc8b7f6](https://github.com/code6x/pullgate/commit/fc8b7f6075deaf99f1f2e8a0f776a207e1406052)), closes [#161](https://github.com/code6x/pullgate/issues/161)
* **bootstrap:** send the new deploy key line to the owner's chat ([#232](https://github.com/code6x/pullgate/issues/232)) ([fc626a2](https://github.com/code6x/pullgate/commit/fc626a2bab52435134b00e4fd40f2f508f423bc3))
* keep the pinned, checked gh, and check recipes with it on a host with no good gh ([#190](https://github.com/code6x/pullgate/issues/190)) ([ce5a698](https://github.com/code6x/pullgate/commit/ce5a6986a02866092160018140431e4361e5c24b)), closes [#160](https://github.com/code6x/pullgate/issues/160)
* recipes print the most important warnings of a summary first ([#225](https://github.com/code6x/pullgate/issues/225)) ([d1e8e6f](https://github.com/code6x/pullgate/commit/d1e8e6f855a277a19fd5105fa0a17350da98b911))
* **windows:** /update with a tap ([#227](https://github.com/code6x/pullgate/issues/227)) ([222d4b8](https://github.com/code6x/pullgate/commit/222d4b80e33a537abc70638a90cb1e63fd10549a))
* **windows:** check and summary before the question ([#228](https://github.com/code6x/pullgate/issues/228)) ([714e324](https://github.com/code6x/pullgate/commit/714e3244afc5e193ad74af7f429b569fcb1c08eb))


### Bug Fixes

* /update works behind a proxy, and a network error of gh does not blame the release alone ([#223](https://github.com/code6x/pullgate/issues/223)) ([2097138](https://github.com/code6x/pullgate/commit/2097138560441fc7c1471334e3a0572d2520ce46))
* a recipe update keeps on_failure = "pause" and the limits of the owner ([#222](https://github.com/code6x/pullgate/issues/222)) ([93bee37](https://github.com/code6x/pullgate/commit/93bee37b97ebc1e94d937bf1cf927c16041b6e04))
* **bootstrap:** ask for the bot token on the terminal ([#230](https://github.com/code6x/pullgate/issues/230)) ([b0529bc](https://github.com/code6x/pullgate/commit/b0529bc8e095c79b9c870234e6b6afe7aaf932e6))
* **bootstrap:** refuse a check user that is the user of a channel ([#231](https://github.com/code6x/pullgate/issues/231)) ([6ebf190](https://github.com/code6x/pullgate/commit/6ebf190729c91514444ccea88080082b2d09d01a))
* compose recipe: find the services that are off as compose does ([#221](https://github.com/code6x/pullgate/issues/221)) ([f3ac21d](https://github.com/code6x/pullgate/commit/f3ac21d45ca8607acf8ffece88fb4694dcb9ec42)), closes [#208](https://github.com/code6x/pullgate/issues/208)
* one failing chat or a full disk no longer loses or repeats a message ([#218](https://github.com/code6x/pullgate/issues/218)) ([418989a](https://github.com/code6x/pullgate/commit/418989aef8f5a68fd0500950f232637f29a8d3aa))
* quadlet recipe: remove a new unit file after an apply that stopped half way ([#220](https://github.com/code6x/pullgate/issues/220)) ([af928d3](https://github.com/code6x/pullgate/commit/af928d37479922b3e98ed2e52d2145e666985f5d))
* reply and ask again after a git error at the tap ([#217](https://github.com/code6x/pullgate/issues/217)) ([c89cd08](https://github.com/code6x/pullgate/commit/c89cd08be441e36aeb28335c4bb5c66813fd0277))


### Documentation

* say how to report a security problem and how to contribute ([#216](https://github.com/code6x/pullgate/issues/216)) ([75df1d4](https://github.com/code6x/pullgate/commit/75df1d4a0d3abf15ef243e6b2ec708fe66df81ed))

## [0.15.0](https://github.com/code6x/pullgate/compare/v0.14.0...v0.15.0) (2026-12-23)


### Security

* a [watch] pattern that can match no path is reported and still warns ([2c56d29](https://github.com/code6x/pullgate/commit/2c56d290ea9678bf689b814497b609020f7a7817))
* the compose recipe wants a digest on every image of every file ([2c56d29](https://github.com/code6x/pullgate/commit/2c56d290ea9678bf689b814497b609020f7a7817))
* the compose summary shows every option of a named volume that matters for the host ([2c56d29](https://github.com/code6x/pullgate/commit/2c56d290ea9678bf689b814497b609020f7a7817))
* the compose summary shows the worst warnings first, for every file and every extended service ([2c56d29](https://github.com/code6x/pullgate/commit/2c56d290ea9678bf689b814497b609020f7a7817))
* the head of the question says when warnings of the summary are missing ([2c56d29](https://github.com/code6x/pullgate/commit/2c56d290ea9678bf689b814497b609020f7a7817))
* the listener reads Telegram updates in small batches, so taps and commands always get through ([2c56d29](https://github.com/code6x/pullgate/commit/2c56d290ea9678bf689b814497b609020f7a7817))


### Features

* /reboot with a tap, and an "Up again" message after the boot ([#185](https://github.com/code6x/pullgate/issues/185)) ([4133b08](https://github.com/code6x/pullgate/commit/4133b08612017ec19b9f5ac1058fa9df4e856cb7)), closes [#165](https://github.com/code6x/pullgate/issues/165)
* a host check for the whole host, after every apply, after a boot and on a timer, with an optional heartbeat URL ([#169](https://github.com/code6x/pullgate/issues/169)) ([e7e38ba](https://github.com/code6x/pullgate/commit/e7e38bac08fdc7f1d97b72e4aec10f9d1338e4ff)), closes [#163](https://github.com/code6x/pullgate/issues/163)
* ask each approver in their own private chat, with one bot (private_chats) ([#187](https://github.com/code6x/pullgate/issues/187)) ([12e4d9c](https://github.com/code6x/pullgate/commit/12e4d9cca8db2c3bce20dd243e96f19860def648))
* doctor --telegram checks the bot and the chat of every channel ([#189](https://github.com/code6x/pullgate/issues/189)) ([c600d45](https://github.com/code6x/pullgate/commit/c600d455ed0e6e1a4a6c5954e7361ff950dc2442))
* name the approver who decided, in the chat, the status and the events ([#186](https://github.com/code6x/pullgate/issues/186)) ([2d5453d](https://github.com/code6x/pullgate/commit/2d5453d638ca663c4d05200fb35c5902ae23b82e))
* pullgate approver pair and remove ([#188](https://github.com/code6x/pullgate/issues/188)) ([f2b334c](https://github.com/code6x/pullgate/commit/f2b334c4bd37616828dd1c4a0c604cdd114da7ec))


### Bug Fixes

* force TCP for MySQL migration backups ([#203](https://github.com/code6x/pullgate/issues/203)) ([54dd2cf](https://github.com/code6x/pullgate/commit/54dd2cf9e80024dc89574d2acdc3da3271d3a3a9))
* retry unfinished Quadlet restarts after a failed apply ([#199](https://github.com/code6x/pullgate/issues/199)) ([ffe60ce](https://github.com/code6x/pullgate/commit/ffe60ce02b498ef3b2b3e5fdbcd840462c2d0b96)), closes [#192](https://github.com/code6x/pullgate/issues/192)


### Documentation

* list the DBLift PostgreSQL adapter ([#180](https://github.com/code6x/pullgate/issues/180)) ([2fc0753](https://github.com/code6x/pullgate/commit/2fc07539787ac1d09c53692c670afc084ad21a98))

## [0.14.0](https://github.com/code6x/pullgate/compare/v0.13.0...v0.14.0) (2026-12-15)


### Features

* a command names its approver, and root checks it against the instance's approvers ([#178](https://github.com/code6x/pullgate/issues/178)) ([132aa1f](https://github.com/code6x/pullgate/commit/132aa1fbc804f6c48890c5a9c89a55c5dfe5f7fa))
* more than one approval channel ([#182](https://github.com/code6x/pullgate/issues/182)) ([617dd3e](https://github.com/code6x/pullgate/commit/617dd3e0224f320db91345938e99481d46800730))
* pullgate channel-exec runs the approval channel, checked and isolated by root ([#177](https://github.com/code6x/pullgate/issues/177)) ([4e4032a](https://github.com/code6x/pullgate/commit/4e4032a558f1415f34daa5b39ca3aed2a0f3d1ff))
* the approval level signed: passkey signatures checked by root ([#181](https://github.com/code6x/pullgate/issues/181)) ([710f4f8](https://github.com/code6x/pullgate/commit/710f4f8c1b0c368ec8cf4d031cb24cd148aef077))
* the channel plugin contract and its conformance suite; channel-telegram is a builtin plugin ([#175](https://github.com/code6x/pullgate/issues/175)) ([0d83ef4](https://github.com/code6x/pullgate/commit/0d83ef40da80108116734b597da4684bdbb6f1eb))

## [0.13.0](https://github.com/code6x/pullgate/compare/v0.12.0...v0.13.0) (2026-12-10)


### Features

* approvers in listener.toml; root checks who made each decision ([#170](https://github.com/code6x/pullgate/issues/170)) ([fe03654](https://github.com/code6x/pullgate/commit/fe03654dfb2db7ba34ed047d6d0023a92d19e033))
* recipe update and recipe use for an instance whose recipe came from another release source ([#172](https://github.com/code6x/pullgate/issues/172)) ([6cc72d0](https://github.com/code6x/pullgate/commit/6cc72d0e54105fdf2e341b1acd3f7281bbc7311c))
* the promotion rule asks sink-github; root no longer reads the GitHub token ([#173](https://github.com/code6x/pullgate/issues/173)) ([a842f8c](https://github.com/code6x/pullgate/commit/a842f8c27f68e69ab53258fd87ee2eb508e4936c))


### Bug Fixes

* install.sh accepts the token form of GitHub Actions ([#174](https://github.com/code6x/pullgate/issues/174)) ([2d73a2c](https://github.com/code6x/pullgate/commit/2d73a2c7ce6adb12b8bf78e3efc7a605ce0acc34))

## [0.12.0](https://github.com/code6x/pullgate/compare/v0.11.0...v0.12.0) (2026-12-09)


### Features

* **migrate:** adapter contract for migration tools; dbmate, golang-migrate and Atlas become adapters ([#158](https://github.com/code6x/pullgate/issues/158)) ([4615197](https://github.com/code6x/pullgate/commit/4615197caee8d51fea874e7ced754dca04dd7091))
* **migrate:** backup adapters; postgres, mysql, sqlite and command become adapters ([#159](https://github.com/code6x/pullgate/issues/159)) ([cce373f](https://github.com/code6x/pullgate/commit/cce373f5235053300e0c005e102a8bac5035cf04))


### Bug Fixes

* install.sh sends GITHUB_TOKEN to the GitHub API only, so CI does not get a 403 ([#156](https://github.com/code6x/pullgate/issues/156)) ([f21bd90](https://github.com/code6x/pullgate/commit/f21bd9089f3879b56fc75c61efe4dc5c0dc8528c))


### Documentation

* Codex form of the security-reviewer agent as a thin skill ([#121](https://github.com/code6x/pullgate/issues/121)) ([2a797b0](https://github.com/code6x/pullgate/commit/2a797b08369464078f3df6a30731e088ac3319ef))
* wider privacy rule in AGENTS.md ([#120](https://github.com/code6x/pullgate/issues/120)) ([e9ba2fc](https://github.com/code6x/pullgate/commit/e9ba2fc2c15cf8fdb96cb88abf2670b7ed40e0bb))

## [0.11.0](https://github.com/code6x/pullgate/compare/v0.10.0...v0.11.0) (2026-12-06)


### Features

* install.ps1 checks an update through the installed pullgate, and checks its gh first ([#152](https://github.com/code6x/pullgate/issues/152)) ([8597acb](https://github.com/code6x/pullgate/commit/8597acb29e03f938c11d47746ba429553d827f81))
* install.sh and /update use the host's gh first; the pinned gh only on a host without one ([#150](https://github.com/code6x/pullgate/issues/150)) ([b08cca7](https://github.com/code6x/pullgate/commit/b08cca79180eec94ce0d08f7e3dd8a683df2d062)), closes [#142](https://github.com/code6x/pullgate/issues/142)

## [0.10.0](https://github.com/code6x/pullgate/compare/v0.9.0...v0.10.0) (2026-12-06)


### Features

* /update gets pullgate's releases through the release source; install.sh --from-dir ([#145](https://github.com/code6x/pullgate/issues/145)) ([c21f62b](https://github.com/code6x/pullgate/commit/c21f62bac68e3b32d335e402007bde7ecbde12d9))
* a manager gets recipes through the release source of root's allow list ([#148](https://github.com/code6x/pullgate/issues/148)) ([79af5ab](https://github.com/code6x/pullgate/commit/79af5aba2033108127fef2ec42d7abc939889860))
* release rule sets for pullgate itself, and the bridge release to new rules ([#146](https://github.com/code6x/pullgate/issues/146)) ([c8bc6b6](https://github.com/code6x/pullgate/commit/c8bc6b68f886d0c18a9a81923f8470337232610d))
* release sources: the source contract and source-github; recipe fetch downloads through it ([#143](https://github.com/code6x/pullgate/issues/143)) ([81fb2fa](https://github.com/code6x/pullgate/commit/81fb2fa3c5735ea6b9901604501ca94157cb69ab))

## [0.9.0](https://github.com/code6x/pullgate/compare/v0.8.0...v0.9.0) (2026-12-05)


### Features

* /update checks a new release through the verifier of the installed pullgate ([#138](https://github.com/code6x/pullgate/issues/138)) ([6a51772](https://github.com/code6x/pullgate/commit/6a51772c1371c25a0647e156ea7735007c124a14))
* doctor shows each shipped verifier, its version and its gh ([#134](https://github.com/code6x/pullgate/issues/134)) ([b349e72](https://github.com/code6x/pullgate/commit/b349e72012ddc37cf02222af78824db240865ddc))
* verify-sigstore checks a Sigstore bundle itself, for GitHub builds and keyless signatures of other CIs ([#139](https://github.com/code6x/pullgate/issues/139)) ([5896aef](https://github.com/code6x/pullgate/commit/5896aef8f0dd917cbbe701f06f33ed9e9d84fab6))


### Documentation

* the spec of approval channels; Telegram becomes the first channel ([#136](https://github.com/code6x/pullgate/issues/136)) ([7ce43af](https://github.com/code6x/pullgate/commit/7ce43af3e5bea70c4f7898c4b147f7f15c9bd618))

## [0.8.0](https://github.com/code6x/pullgate/compare/v0.7.0...v0.8.0) (2026-12-05)


### Features

* GitHub deployments become the sink-github plugin ([#124](https://github.com/code6x/pullgate/issues/124)) ([217629e](https://github.com/code6x/pullgate/commit/217629e63a98c85f217a73124832a880143823ab)), closes [#112](https://github.com/code6x/pullgate/issues/112)
* plugin mechanism, lifecycle events and sinks, with sink-http ([#123](https://github.com/code6x/pullgate/issues/123)) ([12b3957](https://github.com/code6x/pullgate/commit/12b3957c69503d73d6a7e54c6005018ff6348848))
* recipe fetch checks each recipe through a verifier ([#133](https://github.com/code6x/pullgate/issues/133)) ([e666351](https://github.com/code6x/pullgate/commit/e66635145b86cc40b1340bc5660e643e27ea22bd))
* the artifact verifier contract, verify-gh and its conformance suite ([#132](https://github.com/code6x/pullgate/issues/132)) ([e69b619](https://github.com/code6x/pullgate/commit/e69b619e6fb7f22f8733a2af86f74719504c367f))

## [0.7.0](https://github.com/code6x/pullgate/compare/v0.6.0...v0.7.0) (2026-12-04)


### Features

* an apply that ends with a reboot: apply exits 10, pullgate reboots, health runs after the boot ([#125](https://github.com/code6x/pullgate/issues/125)) ([066fe2d](https://github.com/code6x/pullgate/commit/066fe2d5ac24f2b9e4cff524d56f247338187703))
* check_sandbox = "systemd": check and summary in their own transient units ([#108](https://github.com/code6x/pullgate/issues/108)) ([d00cc54](https://github.com/code6x/pullgate/commit/d00cc545ce75dec40406cef1e854781006060983)), closes [#86](https://github.com/code6x/pullgate/issues/86)
* contrib recipe bootc: stage the OS image by digest, reboot, health after the boot ([#126](https://github.com/code6x/pullgate/issues/126)) ([901104a](https://github.com/code6x/pullgate/commit/901104a7759d3f327e93ef90d1c3d0075f4b9859))
* contrib recipe flux: pin Flux's GitRepository to the approved commit and wait for the Kustomizations at that revision ([#109](https://github.com/code6x/pullgate/issues/109)) ([e02ddcc](https://github.com/code6x/pullgate/commit/e02ddccddd9849ae4f40d913000b1a6fc703795a))
* drift report: [drift] reapply = "ask" adds the button "Apply the same commit again", which makes root ask the normal question ([#101](https://github.com/code6x/pullgate/issues/101)) ([565f5dc](https://github.com/code6x/pullgate/commit/565f5dc60acd7cb23e5c50316da1c5721e65456f))
* drift report: pullgate drift runs a read-only drift command on the applied commit and reports each new drift once ([#100](https://github.com/code6x/pullgate/issues/100)) ([2e868c8](https://github.com/code6x/pullgate/commit/2e868c858997190fb94ecb523fad72512e213635))
* drift report: the ansible recipe ships a drift command, a dry run of the applied commit with one sorted line per changed task ([#102](https://github.com/code6x/pullgate/issues/102)) ([30424f3](https://github.com/code6x/pullgate/commit/30424f3b6a79618429953c3195306c33575b1d01)), closes [#84](https://github.com/code6x/pullgate/issues/84)
* promotion between environments: ask only for a commit that has had success in another GitHub deployments environment ([#128](https://github.com/code6x/pullgate/issues/128)) ([437f605](https://github.com/code6x/pullgate/commit/437f605d4aec97eb99a6b3c4be6713547618f730))
* report changes to pullgate-owned files ([#105](https://github.com/code6x/pullgate/issues/105)) ([69105b7](https://github.com/code6x/pullgate/commit/69105b7a7c69a078ebd2ba454097a658f1e99618))


### Bug Fixes

* run the PR title check as a plain pull_request workflow, so it starts again ([#122](https://github.com/code6x/pullgate/issues/122)) ([9aa3199](https://github.com/code6x/pullgate/commit/9aa3199d9241ce4676ec2b3423592a473ef2bd4e))

## [0.6.0](https://github.com/code6x/pullgate/compare/v0.5.0...v0.6.0) (2026-11-30)


### Features

* [repo] dir: instances that share one repo and one deploy key ([#90](https://github.com/code6x/pullgate/issues/90)) ([eb0f4aa](https://github.com/code6x/pullgate/commit/eb0f4aaededf0dbef4a4a4c368aac0f52ac88a3b))
* add instances from git: a manager instance adds signed recipes from a host repo ([#93](https://github.com/code6x/pullgate/issues/93)) ([735c5ce](https://github.com/code6x/pullgate/commit/735c5ce79661796c47c5bee752e0ccdd85d93c55))
* bootstrap takes the lock of the updates and writes units only as the installed binary ([#92](https://github.com/code6x/pullgate/issues/92)) ([865dfc5](https://github.com/code6x/pullgate/commit/865dfc58bf54a0149a52382c20b6c3f179c39899))
* contrib recipe ansible: playbooks of the repo, a check and summary that run no Ansible program, and a dry run after Apply ([#97](https://github.com/code6x/pullgate/issues/97)) ([4957f5a](https://github.com/code6x/pullgate/commit/4957f5a83439f6792d4c8da1441b4895dce4531d)), closes [#82](https://github.com/code6x/pullgate/issues/82)
* contrib recipe compose, and the frame for the recipes that pullgate ships ([#95](https://github.com/code6x/pullgate/issues/95)) ([4351e9d](https://github.com/code6x/pullgate/commit/4351e9d409a367b0ab6304427218de6bcbf6c146)), closes [#80](https://github.com/code6x/pullgate/issues/80)
* contrib recipe migrate: database migrations with a backup first and on_failure = pause, and docs/database-migrations.md ([#98](https://github.com/code6x/pullgate/issues/98)) ([1b31b74](https://github.com/code6x/pullgate/commit/1b31b74ddad577d1aa7688414317ca14d060c4d2)), closes [#83](https://github.com/code6x/pullgate/issues/83)
* contrib recipe quadlet: Podman Quadlet units with images pinned by digest and no AutoUpdate ([#96](https://github.com/code6x/pullgate/issues/96)) ([be968a7](https://github.com/code6x/pullgate/commit/be968a75068986bd25abeabc190826a15e56661d)), closes [#81](https://github.com/code6x/pullgate/issues/81)


### Documentation

* architecture.md: pullgate is a gate, drivers are signed recipes ([#94](https://github.com/code6x/pullgate/issues/94)) ([b9ad806](https://github.com/code6x/pullgate/commit/b9ad806398f1a954c7f25b5e56b11c290d704609))

## [0.5.0](https://github.com/code6x/pullgate/compare/v0.4.0...v0.5.0) (2026-11-28)


### Features

* /doctor from Telegram ([#73](https://github.com/code6x/pullgate/issues/73)) ([9a0179d](https://github.com/code6x/pullgate/commit/9a0179d5b69a4df2049a0e8c055abe0e38d15ed5)), closes [#50](https://github.com/code6x/pullgate/issues/50)
* add Windows support ([#75](https://github.com/code6x/pullgate/issues/75)) ([aea1b54](https://github.com/code6x/pullgate/commit/aea1b54e34fd152d075f80dd5d6bd804aca47ca0))
* optional GitHub deployments for each apply, rollback and failure ([#76](https://github.com/code6x/pullgate/issues/76)) ([c19080f](https://github.com/code6x/pullgate/commit/c19080f101aab5e89948a102babf4c883d811566)), closes [#66](https://github.com/code6x/pullgate/issues/66)
* release notes from the signed tarball in the update question and notice ([#74](https://github.com/code6x/pullgate/issues/74)) ([791a529](https://github.com/code6x/pullgate/commit/791a5298e0532b0e66a1c7ba11152a55d2eb9ca1))
* Telegram command menu from one command table, and /ask_again ([#71](https://github.com/code6x/pullgate/issues/71)) ([1598169](https://github.com/code6x/pullgate/commit/159816925dbb5c6bdbb22586bec556e64b3647a4)), closes [#69](https://github.com/code6x/pullgate/issues/69)

## [0.4.0](https://github.com/code6x/pullgate/compare/v0.3.0...v0.4.0) (2026-11-26)


### Features

* pullgate bootstrap --recipe, --add and --replace-config, with the recipe in status ([#67](https://github.com/code6x/pullgate/issues/67)) ([c62b642](https://github.com/code6x/pullgate/commit/c62b642843fbf60ec49abede580000c07fe3598d))
* pullgate bootstrap makes the users, directories and units, runs doctor and enables the units ([#60](https://github.com/code6x/pullgate/issues/60)) ([7297a34](https://github.com/code6x/pullgate/commit/7297a347b0c10bca27f274bcc606cd2e683f1e40)), closes [#49](https://github.com/code6x/pullgate/issues/49)
* pullgate doctor, read-back of modes, and receipts so a run never logs asked for a question that was not delivered ([#58](https://github.com/code6x/pullgate/issues/58)) ([e1fd232](https://github.com/code6x/pullgate/commit/e1fd232355e20226348e4ac7d87c450253a89e48)), closes [#28](https://github.com/code6x/pullgate/issues/28)
* pullgate recipe fetch: a recipe from a GitHub release, checked like a release and unpacked ([#62](https://github.com/code6x/pullgate/issues/62)) ([f05980d](https://github.com/code6x/pullgate/commit/f05980de52e0914f932208555e607383034f65a0))
* pullgate recipe update and recipe use, forward only, and bootstrap --recipe in the CI install loop ([#68](https://github.com/code6x/pullgate/issues/68)) ([99c4c44](https://github.com/code6x/pullgate/commit/99c4c4462f752a1be36228cfd12f5f6b90eb1171))

## [0.3.0](https://github.com/code6x/pullgate/compare/v0.2.0...v0.3.0) (2026-11-20)


### Features

* /resume and /ask-again from Telegram, limited so they cannot undo a safety stop ([#52](https://github.com/code6x/pullgate/issues/52)) ([b91914c](https://github.com/code6x/pullgate/commit/b91914c0f38b087742098850441c4ae9f259056d)), closes [#33](https://github.com/code6x/pullgate/issues/33)
* /status and /pause from Telegram ([#51](https://github.com/code6x/pullgate/issues/51)) ([9fa707e](https://github.com/code6x/pullgate/commit/9fa707e9156c36b1dcae1200c6c210eab74e7b70)), closes [#32](https://github.com/code6x/pullgate/issues/32)
* ask less often: settle time, a "nothing to apply" check exit, and one more question after a wait ([#53](https://github.com/code6x/pullgate/issues/53)) ([533f7c9](https://github.com/code6x/pullgate/commit/533f7c9c821fbc23674bd4547a6a25d9144c77a0))
* fix forward after a failed rollback instead of a pause that needs root ([#47](https://github.com/code6x/pullgate/issues/47)) ([91404b8](https://github.com/code6x/pullgate/commit/91404b8e121f5919fe419ece9303351b7749bd04)), closes [#34](https://github.com/code6x/pullgate/issues/34)
* pullgate bootstrap with pairing, so nobody types or pastes the owner ID ([#48](https://github.com/code6x/pullgate/issues/48)) ([4ab136a](https://github.com/code6x/pullgate/commit/4ab136ac4feb80ba3bd2bfb8443169ff3d150d25)), closes [#31](https://github.com/code6x/pullgate/issues/31)
* update pullgate from Telegram: a notice for each new release, /update installs it with its units ([#43](https://github.com/code6x/pullgate/issues/43)) ([8823788](https://github.com/code6x/pullgate/commit/8823788f4ce4d47413af387a2ce3bc6f08f857af)), closes [#9](https://github.com/code6x/pullgate/issues/9)
* WARN: lines of the summary stay in the head of the question, and apply can add short lines to its report ([#54](https://github.com/code6x/pullgate/issues/54)) ([47bf7cc](https://github.com/code6x/pullgate/commit/47bf7cc9db9f119c228cdf3655eb209320fe7a0c))

## [0.2.0](https://github.com/code6x/pullgate/compare/v0.1.1...v0.2.0) (2026-11-17)


### Features

* /help in Telegram, and a hint for messages the bot does not handle ([#38](https://github.com/code6x/pullgate/issues/38)) ([c341ec1](https://github.com/code6x/pullgate/commit/c341ec1441f01f9aee08954d996c08d6a0d80adf)), closes [#26](https://github.com/code6x/pullgate/issues/26)


### Bug Fixes

* --ask-again closes a lost open question, and the listener reports a bad outbox file ([#35](https://github.com/code6x/pullgate/issues/35)) ([38ecde6](https://github.com/code6x/pullgate/commit/38ecde6bc5fb2869f1ec49f42d39f1206de4adb8)), closes [#22](https://github.com/code6x/pullgate/issues/22)
* a failed check notice shows the end of the output, with short tree paths ([#39](https://github.com/code6x/pullgate/issues/39)) ([a7b20af](https://github.com/code6x/pullgate/commit/a7b20afcf01f5558a2a821f11e7745ff37b9fc8d)), closes [#25](https://github.com/code6x/pullgate/issues/25)
* all text from the repo is shown only as code, and SHAs are short ([#37](https://github.com/code6x/pullgate/issues/37)) ([44afa8b](https://github.com/code6x/pullgate/commit/44afa8b6da2aa96e25aa6e6aef05d91c65395003)), closes [#29](https://github.com/code6x/pullgate/issues/29) [#23](https://github.com/code6x/pullgate/issues/23) [#30](https://github.com/code6x/pullgate/issues/30)

## [0.1.1](https://github.com/code6x/pullgate/compare/v0.1.0...v0.1.1) (2026-11-16)


### Bug Fixes

* accept --version and -version as a global flag ([#15](https://github.com/code6x/pullgate/issues/15)) ([5450bbc](https://github.com/code6x/pullgate/commit/5450bbc7683c3ad19a7969ed566540d1e1fa2254))
* pullgate-listen.service gets an [Install] section ([#24](https://github.com/code6x/pullgate/issues/24)) ([053d0aa](https://github.com/code6x/pullgate/commit/053d0aae8208822b7e5c4d2d6f144c5ca68e1bc8))
* the first run works under RestrictSUIDSGID=yes (no setgid outbox) ([#21](https://github.com/code6x/pullgate/issues/21)) ([1236625](https://github.com/code6x/pullgate/commit/12366256c83e6ef0d51511f82c78417f680a890d))

## 0.1.0 (2026-11-12)


### Features

* /check from Telegram to look for a new commit now ([#13](https://github.com/code6x/pullgate/issues/13)) ([fbd8782](https://github.com/code6x/pullgate/commit/fbd8782a7d63b9d18d772dd5fa53b9a15d5f711e))
* install.sh that installs or updates pullgate from a checked release ([#10](https://github.com/code6x/pullgate/issues/10)) ([dd7638d](https://github.com/code6x/pullgate/commit/dd7638d2f2e23c5c081146fb37824b7837c58c49))
* run, listen, apply and status ([#3](https://github.com/code6x/pullgate/issues/3)) ([d5e71ec](https://github.com/code6x/pullgate/commit/d5e71ece0833d859cd4f2818bf8c2bcef7bc6296))


### Documentation

* design, threat model, rules and CI ([#2](https://github.com/code6x/pullgate/issues/2)) ([2bc846d](https://github.com/code6x/pullgate/commit/2bc846d31dd50e302b27b75ee2f05a418e67bd51))
* releasing.md stands alone and asks for no required reviewer ([#12](https://github.com/code6x/pullgate/issues/12)) ([8cc4e3a](https://github.com/code6x/pullgate/commit/8cc4e3aa2740f2ff1652adc601c768ca2729d452))
