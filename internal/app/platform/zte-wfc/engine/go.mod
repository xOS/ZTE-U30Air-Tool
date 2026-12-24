// Keep this source overlay outside the console's Go package discovery.
// scripts/build-ims-sms.sh compiles it in the pinned upstream ims-go module.
module local/zte-u30air-ims-sms

go 1.26.3
