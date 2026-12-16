plugins {
    id("java")
    id("org.springframework.boot") version "4.0.10"
    id("io.spring.dependency-management") version "1.1.7"
}

group = "org.example"
version = "1.0-SNAPSHOT"

repositories {
    mavenCentral()
}

extra["tomcat.version"] = "11.0.30"

dependencies {
    implementation("io.pyroscope:agent:2.10.0")
    implementation("org.jetbrains:annotations:26.0.2")
    implementation("org.springframework.boot:spring-boot-starter-webmvc")
    testImplementation("org.junit.jupiter:junit-jupiter-api:5.8.2")
    testRuntimeOnly("org.junit.jupiter:junit-jupiter-engine:5.8.2")
}

tasks.getByName<Test>("test") {
    useJUnitPlatform()
}
