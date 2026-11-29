# kotlinx.serialization: keep generated serializers for our wire models.
-keepclassmembers class org.sagarsetu.app.** {
    *** Companion;
}
-keepclasseswithmembers class org.sagarsetu.app.** {
    kotlinx.serialization.KSerializer serializer(...);
}
